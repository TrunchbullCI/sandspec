package host

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Names of the tags, or labels, on everything created in a cloud.
const (
	cloudName    = "simbox"         // the sandbox
	cloudOwner   = "simbox-owner"   // the computer that created it
	cloudExpires = "simbox-expires" // in Unix time
)

// cloud is what differs between AWS and Google Cloud.
type cloud interface {
	Name() string
	// arch is the processor of the VMs.
	arch() string
	// template is what VMs are made from, if the network belongs to somebody
	// else. Then nothing calls allow and clean.
	template() string
	// allow lets SSH in from one address, and nothing else from anywhere.
	// It returns what launch needs to apply that to a VM.
	allow(ctx context.Context, owner string, from netip.Addr) (rule string, err error)
	// launch starts a VM that removes itself and its disk at vm.Expires,
	// and returns its ID.
	launch(ctx context.Context, vm cloudVM, rule, userData string) (id string, err error)
	// list returns the VMs of one owner that still exist.
	list(ctx context.Context, owner string) ([]cloudVM, error)
	remove(ctx context.Context, id string) error
	// ready is a command that succeeds once the VM is sure to remove itself.
	ready() string
	// clean removes what allow created.
	clean(ctx context.Context, owner string) error
}

type cloudVM struct {
	Name, Owner, ID, State, Address string
	Running                         bool
	Expires                         time.Time
}

// These are replaced in tests.
var (
	cloudPoll     = 3 * time.Second
	cloudDeadline = 5 * time.Minute
	callerAddress = askAddress
	reachable     = func(address string) bool {
		c, err := net.DialTimeout("tcp", net.JoinHostPort(address, "22"), 4*time.Second)
		if err == nil {
			c.Close()
		}
		return err == nil
	}
)

// askAddress finds the address this computer has on the internet.
func askAddress(ctx context.Context) (netip.Addr, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", "https://checkip.amazonaws.com", nil)
	if err != nil {
		return netip.Addr{}, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("find this computer's public address: %w", err)
	}
	defer resp.Body.Close()
	text, err := io.ReadAll(io.LimitReader(resp.Body, 100))
	if err != nil {
		return netip.Addr{}, err
	}
	a, err := netip.ParseAddr(strings.TrimSpace(string(text)))
	if err != nil || !a.Is4() {
		return netip.Addr{}, fmt.Errorf("find this computer's public address: got %q", text)
	}
	return a, nil
}

// tool runs the command line program of a provider, with the sign-in that it
// already has.
func tool(ctx context.Context, install, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if errors.Is(err, exec.ErrNotFound) {
		return nil, fmt.Errorf("the %s command is not installed; see %s", name, install)
	}
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args[:min(2, len(args))], " "), err, bytes.TrimSpace(append(out, stderr.Bytes()...)))
	}
	return out, nil
}

// identity is the SSH key that this computer uses for its cloud VMs. Its hash
// marks what this computer created.
type identity struct{ dir, public, owner string }

func (i identity) key() string { return filepath.Join(i.dir, "id_ed25519") }

func (i identity) knownHosts(provider, id string) string {
	return filepath.Join(i.dir, "hosts", provider+"-"+strings.ReplaceAll(id, "/", "-"))
}

func loadIdentity(ctx context.Context) (identity, error) {
	i := identity{dir: os.Getenv("SIMBOX_CLOUD_STATE")}
	if i.dir == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return i, err
		}
		i.dir = filepath.Join(dir, "simbox", "cloud")
	}
	if err := os.MkdirAll(filepath.Join(i.dir, "hosts"), 0o700); err != nil {
		return i, err
	}
	shared.Lock()
	defer shared.Unlock()
	if _, err := os.Stat(i.key()); errors.Is(err, fs.ErrNotExist) {
		if _, _, err := newKey(ctx, i.key()); err != nil {
			return i, err
		}
	}
	data, err := os.ReadFile(i.key() + ".pub")
	i.public = strings.TrimSpace(string(data))
	sum := sha256.Sum256([]byte(i.public))
	i.owner = hex.EncodeToString(sum[:5])
	return i, err
}

func newKey(ctx context.Context, file string) (private, public string, err error) {
	if _, err := tool(ctx, "https://www.openssh.com", "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "simbox", "-f", file); err != nil {
		return "", "", err
	}
	a, err := os.ReadFile(file)
	b, err2 := os.ReadFile(file + ".pub")
	return string(a), strings.TrimSpace(string(b)), errors.Join(err, err2)
}

// userData configures a new VM on its first boot, through cloud-init. The VM
// gets its host key from here, so that the first connection can be verified
// already. With expires it also turns itself off at that time.
func userData(public, hostKey string, expires time.Time) (string, error) {
	file := func(path, mode, content string) map[string]string {
		return map[string]string{"path": path, "permissions": mode, "content": content}
	}
	files := []map[string]string{
		file("/etc/ssh/simbox_host_key", "0600", hostKey),
		file("/etc/ssh/sshd_config.d/00-simbox.conf", "0644", "HostKey /etc/ssh/simbox_host_key\nPasswordAuthentication no\n"),
	}
	commands := [][]string{}
	if !expires.IsZero() {
		files = append(files,
			file("/etc/systemd/system/simbox-expire.service", "0644", "[Service]\nType=oneshot\nExecStart=/usr/bin/systemctl poweroff --force\n"),
			file("/etc/systemd/system/simbox-expire.timer", "0644", "[Timer]\nOnCalendar="+expires.UTC().Format("2006-01-02 15:04:05")+" UTC\nAccuracySec=1s\nPersistent=true\n\n[Install]\nWantedBy=timers.target\n"),
		)
		commands = append(commands, []string{"systemctl", "enable", "--now", "simbox-expire.timer"})
	}
	// JSON is also YAML.
	data, err := json.Marshal(map[string]any{
		"users": []any{map[string]any{
			"name": "simbox", "shell": "/bin/bash", "lock_passwd": true, "sudo": "ALL=(ALL) NOPASSWD:ALL", "ssh_authorized_keys": []string{public},
		}},
		"write_files": files,
		"runcmd":      append(commands, []string{"systemctl", "restart", "ssh"}),
	})
	return "#cloud-config\n" + string(data) + "\n", err
}

func cloudMachine(c cloud, me identity, vm cloudVM) *machine {
	return sshMachine(c.Name()+" vm "+vm.Name, "simbox@"+vm.Address,
		"-F", "/dev/null", "-i", me.key(), "-o", "IdentitiesOnly=yes", "-o", "ConnectTimeout=10",
		"-o", "UserKnownHostsFile=\""+me.knownHosts(c.Name(), vm.ID)+"\"", "-o", "GlobalKnownHostsFile=/dev/null",
		"-o", "HostKeyAlias=simbox", "-o", "StrictHostKeyChecking=yes")
}

func named(all []cloudVM, name string) (cloudVM, bool) {
	for _, vm := range all {
		if vm.Name == name {
			return vm, true
		}
	}
	return cloudVM{}, false
}

// reach returns a VM that exists. This computer may have moved to another
// address since it was created.
func reach(ctx context.Context, c cloud, me identity, vm cloudVM) (*machine, error) {
	if !vm.Running {
		return nil, fmt.Errorf("%s: the VM of %s is %s; \"down\" removes it", c.Name(), vm.Name, vm.State)
	}
	if c.template() == "" && !reachable(vm.Address) {
		from, err := callerAddress(ctx)
		if err != nil {
			return nil, err
		}
		shared.Lock()
		_, err = c.allow(ctx, me.owner, from)
		shared.Unlock()
		if err != nil {
			return nil, err
		}
	}
	return cloudMachine(c, me, vm), nil
}

func cloudCreate(ctx context.Context, c cloud, name string, ttl time.Duration, progress func(string)) (created VM, err error) {
	if progress == nil {
		progress = func(string) {}
	}
	me, err := loadIdentity(ctx)
	if err != nil {
		return nil, err
	}
	all, err := c.list(ctx, me.owner)
	if err != nil {
		return nil, err
	}
	if vm, ok := named(all, name); ok {
		m, err := reach(ctx, c, me, vm)
		if err != nil {
			return nil, err
		}
		return m, m.install(ctx, progress)
	}
	if ttl < 5*time.Minute {
		return nil, errors.New("a cloud VM needs a TTL of at least five minutes")
	}
	// Compiled first, so that a mistake there costs nothing.
	if _, err := helper(ctx, c.arch()); err != nil {
		return nil, err
	}
	rule, open := "", "from the template "+c.template()
	if c.template() == "" {
		from, err := callerAddress(ctx)
		if err != nil {
			return nil, err
		}
		shared.Lock()
		rule, err = c.allow(ctx, me.owner, from)
		shared.Unlock()
		if err != nil {
			return nil, err
		}
		open = "open to " + from.String() + " only"
	}
	tmp, err := os.MkdirTemp("", "simbox-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	hostKey, hostPublic, err := newKey(ctx, filepath.Join(tmp, "host"))
	if err != nil {
		return nil, err
	}
	want := cloudVM{Name: name, Owner: me.owner, Expires: time.Now().Add(ttl)}
	data, err := userData(me.public, hostKey, want.Expires)
	if err != nil {
		return nil, err
	}
	file := filepath.Join(tmp, "user-data")
	if err := os.WriteFile(file, []byte(data), 0o600); err != nil {
		return nil, err
	}
	progress("creating a VM on " + c.Name() + ", " + open)
	id := ""
	defer func() {
		if err == nil {
			return
		}
		ctx := context.WithoutCancel(ctx)
		if id != "" {
			err = errors.Join(err, c.remove(ctx, id))
		} else if gone := cloudDestroy(ctx, c, name); !errors.Is(gone, errNone) {
			err = errors.Join(err, gone)
		}
	}()
	id, err = c.launch(ctx, want, rule, file)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(me.knownHosts(c.Name(), id), []byte("simbox "+hostPublic+"\n"), 0o600); err != nil {
		return nil, err
	}
	last := errors.New("it has no address")
	for deadline := time.Now().Add(cloudDeadline); ; {
		all, err := c.list(ctx, me.owner)
		if err != nil {
			last = err
		}
		if vm, ok := named(all, name); ok && vm.Running && vm.Address != "" {
			m := cloudMachine(c, me, vm)
			// It must be sure to end before anything is put on it.
			if _, last = m.run(ctx, c.ready()); last == nil {
				return m, m.install(ctx, progress)
			}
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("the VM on %s did not get ready in time: %w", c.Name(), last)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(cloudPoll):
		}
	}
}

func cloudFind(ctx context.Context, c cloud, name string) (VM, error) {
	me, err := loadIdentity(ctx)
	if err != nil {
		return nil, err
	}
	all, err := c.list(ctx, me.owner)
	if err != nil {
		return nil, err
	}
	vm, ok := named(all, name)
	if !ok {
		return nil, fmt.Errorf("%s: %w: %s", c.Name(), errNone, name)
	}
	return reach(ctx, c, me, vm)
}

func cloudList(ctx context.Context, c cloud) ([]Entry, error) {
	me, err := loadIdentity(ctx)
	if err != nil {
		return nil, err
	}
	all, err := c.list(ctx, me.owner)
	var list []Entry
	for _, vm := range all {
		list = append(list, Entry{Name: vm.Name, Provider: c.Name(), ID: vm.ID, State: vm.State, Expires: vm.Expires})
	}
	return list, err
}

func cloudDestroy(ctx context.Context, c cloud, name string) error {
	me, err := loadIdentity(ctx)
	if err != nil {
		return err
	}
	all, err := c.list(ctx, me.owner)
	if err != nil {
		return err
	}
	found := false
	for _, vm := range all {
		if vm.Name != name {
			continue
		}
		found = true
		if err := c.remove(ctx, vm.ID); err != nil {
			return err
		}
		_ = os.Remove(me.knownHosts(c.Name(), vm.ID))
	}
	if !found {
		return fmt.Errorf("%s: %w: %s", c.Name(), errNone, name)
	}
	return nil
}

func cloudClean(ctx context.Context, c cloud) error {
	me, err := loadIdentity(ctx)
	if err != nil {
		return err
	}
	left, err := c.list(ctx, me.owner)
	if err != nil {
		return err
	}
	if len(left) > 0 {
		return fmt.Errorf("%s: %d VMs are left; remove them first", c.Name(), len(left))
	}
	// Host keys of VMs that ended by themselves.
	old, _ := filepath.Glob(me.knownHosts(c.Name(), "*"))
	for _, f := range old {
		_ = os.Remove(f)
	}
	if c.template() != "" {
		return nil
	}
	return c.clean(ctx, me.owner)
}

// tagged reads the marks of a VM, and reports whether owner created it.
func tagged(vm *cloudVM, tags map[string]string, owner string) bool {
	vm.Name, vm.Owner = tags[cloudName], tags[cloudOwner]
	if n, err := strconv.ParseInt(tags[cloudExpires], 10, 64); err == nil {
		vm.Expires = time.Unix(n, 0)
	}
	return vm.Name != "" && vm.Owner == owner
}

func (vm cloudVM) tags() map[string]string {
	return map[string]string{cloudName: vm.Name, cloudOwner: vm.Owner, cloudExpires: strconv.FormatInt(vm.Expires.Unix(), 10)}
}
