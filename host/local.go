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
		return nil, fmt.Errorf("there is no Lima instance %q; the README of sandspec says under \"Hosts\" how to create it", name)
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

func (l Lima) List(ctx context.Context) ([]Entry, error) {
	return listOne(ctx, l.machine(), l.Name(), l.instance())
}

func (l Lima) Destroy(ctx context.Context, name string) error {
	return destroyOne(ctx, l.machine(), name)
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
