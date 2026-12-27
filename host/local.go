package host

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Lima runs sandboxes in a Lima VM on a Mac, for development. The VM is shared
// by later sandboxes and holds one at a time.
type Lima struct {
	Instance string // SIMBOX_INSTANCE, or "simbox" by default
}

func (Lima) Name() string { return "lima" }

func (l Lima) instance() string { return cmp.Or(l.Instance, os.Getenv("SIMBOX_INSTANCE"), "simbox") }

func (l Lima) machine() *machine {
	name := l.instance()
	return &machine{label: "lima " + name, shell: func(script string) []string {
		return []string{"limactl", "shell", "--workdir", "/", name, "sudo", "-n", "sh", "-c", script}
	}}
}

func (l Lima) Create(ctx context.Context, _ string, _ time.Duration, progress func(string)) (VM, error) {
	name := l.instance()
	out, err := exec.CommandContext(ctx, "limactl", "list", name, "--format", "{{.Status}}").Output()
	switch status := strings.TrimSpace(string(out)); {
	case errors.Is(err, exec.ErrNotFound):
		return nil, errors.New("Lima is not installed; run \"brew install lima\"")
	case err != nil || status == "":
		return nil, noInstance(name)
	case status != "Running":
		if out, err := exec.CommandContext(ctx, "limactl", "start", "--tty=false", name).CombinedOutput(); err != nil {
			return nil, fmt.Errorf("start Lima: %w: %s", err, out)
		}
	}
	m := l.machine()
	return m, m.install(ctx, progress)
}

func (l Lima) Find(ctx context.Context, name string) (VM, error) {
	return findOne(ctx, l.machine(), name)
}

// List includes the copies made for comparisons.
func (l Lima) List(ctx context.Context) ([]Entry, error) {
	all, err := limaList(ctx)
	if err != nil {
		return nil, err
	}
	var list []Entry
	if all[l.instance()] == "Running" {
		if list, err = listOne(ctx, l.machine(), l.Name(), l.instance()); err != nil {
			return nil, err
		}
	}
	copies, err := limaCopies{l}.List(ctx)
	return append(list, copies...), err
}

func (l Lima) Destroy(ctx context.Context, name string) error {
	if err := (limaCopies{l}).Destroy(ctx, name); !errors.Is(err, errNone) {
		return err
	}
	return destroyOne(ctx, l.machine(), name)
}

// limaCopies makes a copy of a Lima VM for each name. Copies share the disk
// blocks they have not changed, so one takes a moment and little space.
type limaCopies struct{ Lima }

func (l limaCopies) copy(name string) string { return l.instance() + "-copy-" + name }

func (l limaCopies) Create(ctx context.Context, name string, ttl time.Duration, progress func(string)) (VM, error) {
	from, to := l.instance(), l.copy(name)
	if progress != nil {
		progress("copying the Lima VM " + from)
	}
	if err := l.clone(ctx, from, to); err != nil {
		return nil, err
	}
	fail := func(err error) (VM, error) {
		return nil, errors.Join(err, l.Destroy(context.WithoutCancel(ctx), name))
	}
	if _, err := limactl(ctx, "start", "--tty=false", to); err != nil {
		return fail(err)
	}
	m := Lima{Instance: to}.machine()
	// It turns itself off in the end. Its disk stays until it is destroyed.
	if _, err := m.run(ctx, fmt.Sprintf("systemd-run --quiet --on-active=%ds systemctl poweroff", int(ttl.Seconds()))); err != nil {
		return fail(err)
	}
	if err := m.install(ctx, progress); err != nil {
		return fail(err)
	}
	return m, nil
}

// clone copies the VM, which has to be off for that.
func (l limaCopies) clone(ctx context.Context, from, to string) error {
	shared.Lock()
	defer shared.Unlock()
	all, err := limaList(ctx)
	if err != nil {
		return err
	}
	switch all[from] {
	case "":
		return noInstance(from)
	case "Running":
		busy, err := listOne(ctx, l.machine(), "", "")
		if err != nil {
			return err
		}
		if len(busy) > 0 {
			return fmt.Errorf("the sandbox %s runs in the Lima VM %s, which cannot be copied until it is gone; \"down\" removes it", busy[0].Name, from)
		}
		if _, err := limactl(ctx, "stop", from); err != nil {
			return err
		}
	}
	_, err = limactl(ctx, "clone", "--tty=false", from, to)
	return err
}

func (l limaCopies) List(ctx context.Context) ([]Entry, error) {
	all, err := limaList(ctx)
	var list []Entry
	for instance, status := range all {
		if name, ok := strings.CutPrefix(instance, l.copy("")); ok {
			list = append(list, Entry{Name: name, Provider: l.Name(), ID: instance, State: strings.ToLower(status)})
		}
	}
	return list, err
}

func (l limaCopies) Find(ctx context.Context, name string) (VM, error) {
	all, err := limaList(ctx)
	if err == nil && all[l.copy(name)] == "" {
		err = fmt.Errorf("lima: %w: %s", errNone, name)
	}
	return Lima{Instance: l.copy(name)}.machine(), err
}

func (l limaCopies) Destroy(ctx context.Context, name string) error {
	if _, err := l.Find(ctx, name); err != nil {
		return err
	}
	_, err := limactl(ctx, "delete", "--force", l.copy(name))
	return err
}

func (limaCopies) Clean(context.Context) error { return nil }

func limactl(ctx context.Context, args ...string) ([]byte, error) {
	return tool(ctx, "https://lima-vm.io/docs/installation", "limactl", args...)
}

// limaList returns the status of every Lima VM.
func limaList(ctx context.Context) (map[string]string, error) {
	out, err := limactl(ctx, "list", "--format", "{{.Name}} {{.Status}}")
	all := map[string]string{}
	for line := range strings.Lines(string(out)) {
		if name, status, ok := strings.Cut(strings.TrimSpace(line), " "); ok {
			all[name] = status
		}
	}
	return all, err
}

func noInstance(name string) error {
	return fmt.Errorf("there is no Lima instance %q; the README of sandspec says under \"Hosts\" how to create it", name)
}

// SSH runs sandboxes on a machine you can reach as root. Setup changes that
// machine, so it must be one you can throw away.
type SSH struct {
	Target     string // user@host or a name from your SSH configuration
	Throwaway  bool   // confirms that the machine is not used for anything else
	SkipPrompt bool   // accept a host key seen for the first time
}

func (SSH) Name() string { return "ssh" }

func (s SSH) machine() *machine {
	var options []string
	if s.SkipPrompt {
		options = append(options, "-o", "StrictHostKeyChecking=accept-new")
	}
	return sshMachine("ssh "+s.Target, s.Target, options...)
}

func sshMachine(label, target string, options ...string) *machine {
	return &machine{label: label, shell: func(script string) []string {
		argv := append([]string{"ssh", "-T", "-o", "BatchMode=yes", "-o", "ServerAliveInterval=15"}, options...)
		quoted := "'" + strings.ReplaceAll(script, "'", `'\''`) + "'"
		return append(argv, "--", target, `if [ "$(id -u)" = 0 ]; then exec sh -c `+quoted+`; else exec sudo -n sh -c `+quoted+`; fi`)
	}}
}

func (s SSH) check() error {
	if s.Target == "" || strings.HasPrefix(s.Target, "-") {
		return fmt.Errorf("%q is not an SSH target", s.Target)
	}
	if !s.Throwaway {
		return fmt.Errorf("sandbox setup runs as root on %s; confirm that it is a throwaway machine", s.Target)
	}
	return nil
}

func (s SSH) Create(ctx context.Context, _ string, _ time.Duration, progress func(string)) (VM, error) {
	if err := s.check(); err != nil {
		return nil, err
	}
	m := s.machine()
	return m, m.install(ctx, progress)
}

func (s SSH) Find(ctx context.Context, name string) (VM, error) {
	if err := s.check(); err != nil {
		return nil, err
	}
	return findOne(ctx, s.machine(), name)
}

func (s SSH) List(ctx context.Context) ([]Entry, error) {
	if err := s.check(); err != nil {
		return nil, err
	}
	return listOne(ctx, s.machine(), s.Name(), s.Target)
}

func (s SSH) Destroy(ctx context.Context, name string) error {
	if err := s.check(); err != nil {
		return err
	}
	return destroyOne(ctx, s.machine(), name)
}

// listOne asks the helper of a VM that holds at most one sandbox.
func listOne(ctx context.Context, m *machine, provider, id string) ([]Entry, error) {
	out, err := m.run(ctx, "test ! -x "+remoteHelper+" || "+remoteHelper+" status")
	if err != nil {
		return nil, err
	}
	var i struct {
		Sandbox string
		Expires time.Time
	}
	if out == "" || json.Unmarshal([]byte(out), &i) != nil || i.Sandbox == "" {
		return nil, nil
	}
	return []Entry{{Name: i.Sandbox, Provider: provider, ID: id, State: "running", Expires: i.Expires}}, nil
}

func findOne(ctx context.Context, m *machine, name string) (VM, error) {
	all, err := listOne(ctx, m, "", "")
	if err != nil {
		return nil, err
	}
	if len(all) == 0 || all[0].Name != name {
		return nil, fmt.Errorf("%s: %w: %s", m.label, errNone, name)
	}
	return m, nil
}

func destroyOne(ctx context.Context, m *machine, name string) error {
	if _, err := findOne(ctx, m, name); err != nil {
		return err
	}
	return m.quit(ctx)
}
