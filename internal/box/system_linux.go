package box

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/TrunchbullCI/sandspec/backend"
	"github.com/TrunchbullCI/sandspec/internal/proxy"
	"github.com/TrunchbullCI/sandspec/internal/wire"
)

const (
	stateDir    = "/var/lib/simbox"
	bootTimeout = 90 * time.Second
)

// system is a declared sandbox with systemd running in it.
type system struct {
	plan    *wire.Plan
	cgroup  *cgroup
	init    *cgroup
	cmd     *exec.Cmd
	control *os.File
	console *tail
	gateway *gateway
	proxies []*proxy.Proxy
	access  map[string]map[string]string
	disk    string
	runs    int
	restore []func()

	stopOnce sync.Once
	stopErr  error
}

// tail keeps the end of what systemd prints.
type tail struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - 16<<10; over > 0 {
		t.buf = t.buf[over:]
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.buf))
}

// bootSetup is what the first process needs to build the root and become
// systemd.
type bootSetup struct {
	Name  string
	Lower []string
	Disk  string
	Tmpfs []wire.Tmpfs
	// Sysctls are set from inside, where the namespaces are the sandbox's.
	Sysctls map[string]string
	// Access is what each user of a proxy has to know.
	Access map[string]map[string]string
}

// boot starts systemd on a clean copy of the layers.
func (d *daemon) boot(ctx context.Context, p *wire.Plan, lower []string) (s *system, err error) {
	s = &system{plan: p, console: &tail{}}
	defer func() {
		if err != nil {
			if text := s.console.String(); text != "" {
				err = fmt.Errorf("%w; systemd said: %s", err, text)
			}
			err = errors.Join(err, s.stop())
		}
	}()
	d.boots++
	if s.cgroup, err = d.group.create(d.boots, backend.Limits(p.Limits)); err != nil {
		return s, err
	}
	if err := s.cgroup.share(); err != nil {
		return s, protectionError(backend.Memory, err)
	}
	if p.CPULimits && s.cgroup.fs.cpuV1 != "" {
		return s, errors.New("a service has a CPU limit, and this machine cannot enforce one: its CPU controller is in cgroup v1. The limit for the whole sandbox works")
	}
	if s.init, err = s.cgroup.child("system"); err != nil {
		return s, err
	}
	if s.disk, err = makeDisk(d.boots, p.Limits.Disk); err != nil {
		return s, protectionError(backend.Disk, err)
	}
	if err := s.rememberSysctls(); err != nil {
		return s, err
	}
	if err := s.openProxies(d.connections); err != nil {
		return s, err
	}
	if err := s.fork(d.forker); err != nil {
		return s, err
	}
	if err := json.NewEncoder(s.control).Encode(bootSetup{Name: p.Name, Lower: lower, Disk: s.disk, Tmpfs: p.Tmpfs, Sysctls: p.Sysctls, Access: s.access}); err != nil {
		return s, err
	}
	if err := s.await("mounted"); err != nil {
		return s, err
	}
	netns, err := os.Open(fmt.Sprintf("/proc/%d/ns/net", s.cmd.Process.Pid))
	if err != nil {
		return s, err
	}
	defer netns.Close()
	if s.gateway, err = newGateway(netns, p, s.proxies, d.connections); err != nil {
		return s, protectionError(backend.Network, err)
	}
	if err := inNamespace(netns, func() error { return writeSysctls(p.Sysctls, true) }); err != nil {
		return s, err
	}
	if _, err := s.control.Write([]byte{'\n'}); err != nil {
		return s, err
	}
	if err := s.await(""); err != nil {
		return s, err
	}
	return s, s.waitForServices(ctx)
}

// openProxies prepares the declared proxies and gives their users tokens,
// which are new each time the sandbox starts.
func (s *system) openProxies(log *feed) error {
	s.access = map[string]map[string]string{}
	for _, declared := range s.plan.Proxies {
		x, err := proxy.New(declared, func(c wire.Connection) { log.add(c) })
		if err != nil {
			return err
		}
		s.proxies = append(s.proxies, x)
		name := strings.ToUpper(strings.ReplaceAll(declared.Name, "-", "_"))
		for _, user := range declared.Users {
			token := rand.Text()
			x.Grant(token, user)
			if s.access[user] == nil {
				s.access[user] = map[string]string{}
			}
			s.access[user][name+"_URL"] = fmt.Sprintf("http://%s:%d", wire.Gateway, declared.Port)
			s.access[user][name+"_TOKEN"] = token
		}
	}
	return nil
}

func (s *system) proxy(name string) (*proxy.Proxy, error) {
	for _, x := range s.proxies {
		if x.Name == name {
			return x, nil
		}
	}
	return nil, fmt.Errorf("there is no proxy %q", name)
}

// env is what every command of a user gets.
func (s *system) env(user string) map[string]string {
	all := maps.Clone(s.access[user])
	if all == nil {
		all = map[string]string{}
	}
	maps.Copy(all, s.plan.Env)
	return all
}

// makeDisk creates the filesystem that takes everything the sandbox writes.
// Its size is the disk limit.
func makeDisk(id int, size int64) (string, error) {
	dir := filepath.Join(stateDir, "live", strconv.Itoa(os.Getpid())+"-"+strconv.Itoa(id))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, makeFilesystem(dir+".img", dir, size)
}

// makeFilesystem mounts a new filesystem of a fixed size on dir.
func makeFilesystem(image, dir string, size int64) error {
	f, err := os.OpenFile(image, os.O_CREATE|os.O_TRUNC|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	if err := errors.Join(f.Truncate(size), f.Close()); err != nil {
		return err
	}
	if out, err := exec.Command("mkfs.ext4", "-q", "-m", "0", "-O", "^has_journal", "-E", "lazy_itable_init=1", image).CombinedOutput(); err != nil {
		return fmt.Errorf("mkfs.ext4: %w: %s", err, out)
	}
	return mountImage(image, dir)
}

func mountImage(image, dir string) error {
	if out, err := exec.Command("mount", "-o", "loop,noatime", image, dir).CombinedOutput(); err != nil {
		return fmt.Errorf("mount: %w: %s", err, out)
	}
	return nil
}

func removeDisk(dir string) error {
	var err error
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if err = unix.Unmount(dir, 0); err == nil || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOENT) {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("unmount the sandbox's disk: %w", err)
		}
	}
	return errors.Join(os.RemoveAll(dir), os.RemoveAll(dir+".img"))
}

func (s *system) fork(f *forker) error {
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	s.control = os.NewFile(uintptr(pair[0]), "control")
	far := os.NewFile(uintptr(pair[1]), "control")
	defer far.Close()
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	defer w.Close()
	go func() {
		io.Copy(s.console, r)
		r.Close()
	}()
	dir, err := os.Open(s.init.file(""))
	if err != nil {
		return err
	}
	defer dir.Close()
	cmd := exec.Command("/proc/self/exe", "sysinit")
	cmd.Stdout, cmd.Stderr = w, w
	cmd.ExtraFiles = []*os.File{far}
	cmd.Env = []string{}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: unix.CLONE_NEWNS | unix.CLONE_NEWPID | unix.CLONE_NEWNET |
			unix.CLONE_NEWIPC | unix.CLONE_NEWUTS | unix.CLONE_NEWCGROUP,
		UseCgroupFD: true, CgroupFD: int(dir.Fd()), Pdeathsig: unix.SIGKILL, Setsid: true,
	}
	if err := f.do(cmd.Start); err != nil {
		return protectionError(backend.Processes, fmt.Errorf("create namespaces: %w", err))
	}
	s.cmd = cmd
	if err := s.init.add(cmd.Process.Pid); err != nil {
		return protectionError(backend.CPU, err)
	}
	return nil
}

func (s *system) await(want string) error {
	var got stage
	err := json.NewDecoder(io.LimitReader(oneLine{s.control}, 64<<10)).Decode(&got)
	switch {
	case errors.Is(err, io.EOF) && want == "":
		return nil
	case err != nil:
		return fmt.Errorf("the sandbox failed while starting: %w", err)
	case got.Error != "":
		return errors.New(got.Error)
	case got.Name != want:
		return fmt.Errorf("the sandbox reported %q, want %q", got.Name, want)
	}
	return nil
}

func sysctlPath(name string) string {
	return filepath.Join("/proc/sys", strings.ReplaceAll(name, ".", "/"))
}

func isNetwork(sysctl string) bool { return strings.HasPrefix(sysctlPath(sysctl), "/proc/sys/net/") }

func writeSysctls(all map[string]string, network bool) error {
	for k, v := range all {
		if isNetwork(k) != network {
			continue
		}
		if err := os.WriteFile(sysctlPath(k), []byte(v), 0); err != nil {
			return fmt.Errorf("sysctl %s: %w", k, err)
		}
	}
	return nil
}

// rememberSysctls keeps the VM's values. Which settings belong to a namespace
// and which to the whole VM depends on the kernel, so all are put back.
func (s *system) rememberSysctls() error {
	for k := range s.plan.Sysctls {
		if isNetwork(k) {
			continue
		}
		name := sysctlPath(k)
		old, err := os.ReadFile(name)
		if err != nil {
			return fmt.Errorf("sysctl %s: %w", k, err)
		}
		s.restore = append(s.restore, func() {
			if now, err := os.ReadFile(name); err == nil && string(now) != string(old) {
				_ = os.WriteFile(name, old, 0)
			}
		})
	}
	return nil
}

// waitForServices returns when systemd has finished starting.
func (s *system) waitForServices(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, bootTimeout)
	defer cancel()
	for {
		c, err := s.enter(entry{Exec: wire.Exec{Args: []string{"systemctl", "is-system-running", "--wait"}, Timeout: bootTimeout}})
		if err != nil {
			return err
		}
		out, _ := io.ReadAll(io.LimitReader(c.stdout, 4096))
		c.wait()
		if err := c.stop(); err != nil {
			return err
		}
		switch state := strings.TrimSpace(string(out)); state {
		case "running", "degraded":
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("systemd did not finish starting: %w", ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (s *system) running() bool {
	return s.cmd != nil && syscall.Kill(s.cmd.Process.Pid, 0) == nil
}

func (s *system) stop() error {
	s.stopOnce.Do(func() {
		if s.gateway != nil {
			s.gateway.close()
		}
		if s.cgroup != nil {
			s.stopErr = s.cgroup.remove()
		}
		if s.cmd != nil {
			_ = s.cmd.Wait() // killed above
		}
		if s.control != nil {
			s.control.Close()
		}
		if s.disk != "" {
			s.stopErr = errors.Join(s.stopErr, removeDisk(s.disk))
		}
		for _, undo := range s.restore {
			undo()
		}
	})
	return s.stopErr
}

// SystemInit is the first process of a sandbox. It builds the root filesystem
// and becomes systemd.
func SystemInit() {
	runtime.LockOSThread()
	control := os.NewFile(3, "control")
	enc := json.NewEncoder(control)
	fail := func(err error) {
		_ = enc.Encode(stage{Error: err.Error()})
		os.Exit(1)
	}
	in := bufio.NewReader(control)
	line, err := in.ReadBytes('\n')
	if err != nil {
		os.Exit(1)
	}
	var b bootSetup
	if err := json.Unmarshal(line, &b); err != nil {
		fail(err)
	}
	if err := b.build(); err != nil {
		fail(err)
	}
	_ = enc.Encode(stage{Name: "mounted"})
	if _, err := in.ReadByte(); err != nil {
		os.Exit(1)
	}
	// These reach past the sandbox into the VM's kernel.
	for _, c := range []uintptr{
		unix.CAP_SYS_MODULE, unix.CAP_SYS_RAWIO, unix.CAP_SYS_TIME, unix.CAP_SYSLOG,
		unix.CAP_MAC_ADMIN, unix.CAP_MAC_OVERRIDE,
	} {
		if err := unix.Prctl(unix.PR_CAPBSET_DROP, c, 0, 0, 0); err != nil {
			fail(err)
		}
	}
	if err := unix.CloseRange(3, ^uint(0), unix.CLOSE_RANGE_CLOEXEC); err != nil {
		fail(err)
	}
	const systemd = "/sbin/init"
	fail(fmt.Errorf("run systemd: %w", syscall.Exec(systemd,
		[]string{systemd, "--log-target=journal-or-kmsg", "--show-status=0"},
		[]string{"container=simbox", "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C.UTF-8"})))
}

// mountOverlay puts the layers together, the newest first in lower.
func mountOverlay(lower []string, upper, work, root string) error {
	for _, dir := range append([]string{upper, work, root}, lower...) {
		if strings.ContainsAny(dir, ":,\\") {
			return fmt.Errorf("path %q must not contain ':', ',' or '\\'", dir)
		}
	}
	for _, dir := range []string{upper, work, root} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return mount{"overlay", root, "overlay", 0, fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s", strings.Join(lower, ":"), upper, work)}.do()
}

func (b *bootSetup) build() error {
	if err := writeSysctls(b.Sysctls, false); err != nil {
		return err
	}
	if err := (mount{"", "/", "", unix.MS_REC | unix.MS_PRIVATE, ""}).do(); err != nil {
		return err
	}
	root := filepath.Join(b.Disk, "root")
	if err := mountOverlay(b.Lower, filepath.Join(b.Disk, "upper"), filepath.Join(b.Disk, "work"), root); err != nil {
		return err
	}
	id := sha256.Sum256([]byte("simbox " + b.Name))
	for name, text := range map[string]string{
		"hostname":    b.Name + "\n",
		"hosts":       "127.0.0.1 localhost\n::1 localhost\n127.0.1.1 " + b.Name + "\n",
		"machine-id":  hex.EncodeToString(id[:16]) + "\n",
		"resolv.conf": "nameserver " + wire.Gateway + "\n",
	} {
		full := filepath.Join(root, "etc", name)
		_ = os.Remove(full)
		if err := errors.Join(os.WriteFile(full, []byte(text), 0o644), os.Chmod(full, 0o644)); err != nil {
			return err
		}
	}
	if err := mountKernel(root); err != nil {
		return err
	}
	for _, m := range []mount{
		{"sysfs", filepath.Join(root, "sys"), "sysfs", noExtras | unix.MS_NOEXEC | unix.MS_RDONLY, ""},
		{"cgroup2", filepath.Join(root, "sys/fs/cgroup"), "cgroup2", noExtras | unix.MS_NOEXEC, ""},
		{"tmpfs", filepath.Join(root, "run"), "tmpfs", noExtras, "mode=0755,size=20%"},
	} {
		if err := m.do(); err != nil {
			return err
		}
	}
	if err := pivot(root); err != nil {
		return err
	}
	for _, t := range b.Tmpfs {
		if err := mountTmpfs(t); err != nil {
			return fmt.Errorf("tmpfs %s: %w", t.Path, err)
		}
	}
	if err := writeAccess(b.Access); err != nil {
		return err
	}
	return unix.Sethostname([]byte(b.Name))
}

// writeAccess leaves each user's variables in a file only that user can read.
func writeAccess(access map[string]map[string]string) error {
	if err := os.MkdirAll(wire.AccessDir, 0o755); err != nil {
		return err
	}
	for user, vars := range access {
		var text strings.Builder
		for _, k := range slices.Sorted(maps.Keys(vars)) {
			fmt.Fprintf(&text, "%s=%s\n", k, vars[k])
		}
		uid, _, err := owner(user, "")
		if err != nil {
			return err
		}
		name := filepath.Join(wire.AccessDir, user+".env")
		if err := errors.Join(os.WriteFile(name, []byte(text.String()), 0o400), os.Chown(name, uid, -1)); err != nil {
			return err
		}
	}
	return nil
}

func mountTmpfs(t wire.Tmpfs) error {
	uid, gid, err := owner(t.Owner, t.Group)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(t.Path, 0o755); err != nil {
		return err
	}
	return mount{"tmpfs", t.Path, "tmpfs", noExtras, fmt.Sprintf("mode=%o,uid=%d,gid=%d,size=%d", t.Mode, uid, gid, t.Size)}.do()
}

// owner turns names into numbers. Empty names are root.
func owner(name, group string) (uid, gid int, err error) {
	if name != "" {
		a, err := lookUp(name)
		if err != nil {
			return 0, 0, err
		}
		uid = a.uid
	}
	if group != "" {
		if gid, err = lookUpGroup(group); err != nil {
			return 0, 0, err
		}
	}
	return uid, gid, nil
}

func pivot(root string) error {
	if err := unix.Chdir(root); err != nil {
		return err
	}
	if err := unix.PivotRoot(".", "."); err != nil {
		return fmt.Errorf("pivot_root: %w", err)
	}
	if err := unix.Unmount(".", unix.MNT_DETACH); err != nil {
		return fmt.Errorf("detach the old root: %w", err)
	}
	return unix.Chdir("/")
}

// mountKernel mounts /proc and a small /dev. Settings of the whole kernel are
// read-only.
func mountKernel(root string) error {
	proc, dev := filepath.Join(root, "proc"), filepath.Join(root, "dev")
	for _, dir := range []string{proc, dev} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	if err := (mount{"proc", proc, "proc", noExtras | unix.MS_NOEXEC, ""}).do(); err != nil {
		return err
	}
	for _, name := range []string{"sys", "sysrq-trigger"} {
		p := filepath.Join(proc, name)
		if _, err := os.Stat(p); err != nil {
			continue
		}
		if err := bindReadOnly(p, p); err != nil {
			return err
		}
	}
	if err := (mount{"tmpfs", dev, "tmpfs", unix.MS_NOSUID | unix.MS_NOEXEC, "mode=0755,size=4m"}).do(); err != nil {
		return err
	}
	for _, name := range []string{"null", "zero", "full", "random", "urandom", "tty"} {
		target := filepath.Join(dev, name)
		if err := os.WriteFile(target, nil, 0o666); err != nil {
			return err
		}
		if err := (mount{"/dev/" + name, target, "", unix.MS_BIND, ""}).do(); err != nil {
			return err
		}
	}
	for name, target := range map[string]string{
		"fd": "/proc/self/fd", "stdin": "/proc/self/fd/0", "stdout": "/proc/self/fd/1", "stderr": "/proc/self/fd/2", "ptmx": "pts/ptmx",
	} {
		if err := os.Symlink(target, filepath.Join(dev, name)); err != nil {
			return err
		}
	}
	for _, m := range []mount{
		{"devpts", filepath.Join(dev, "pts"), "devpts", unix.MS_NOSUID | unix.MS_NOEXEC, "newinstance,ptmxmode=0666,mode=0620,gid=5"},
		{"tmpfs", filepath.Join(dev, "shm"), "tmpfs", noExtras, "mode=1777,size=64m"},
	} {
		if err := os.Mkdir(m.target, 0o755); err != nil {
			return err
		}
		if err := m.do(); err != nil {
			return err
		}
	}
	return nil
}
