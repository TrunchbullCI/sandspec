package host

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Fly runs each sandbox on its own Fly Machine, through the fly command and
// its sign-in. All of them are in one app that this package creates; its name
// is kept in the user's configuration directory. A Machine destroys itself
// when its time is up.
type Fly struct {
	Org    string // "personal" by default
	Region string // "iad" by default
	Size   string // "shared-cpu-2x" by default
	Memory int    // in MiB, 2048 by default
}

const (
	flyImage = "docker.io/library/buildpack-deps:noble-curl"
	flyMark  = "simbox" // metadata key of our Machines
)

func (Fly) Name() string { return "fly" }

func flyState() (string, error) {
	if p := os.Getenv("SIMBOX_FLY_STATE"); p != "" {
		return p, nil
	}
	dir, err := os.UserConfigDir()
	return filepath.Join(dir, "simbox", "fly-app"), err
}

// flyApp returns the app that this tool created, or "" if there is none.
func flyApp() (string, error) {
	file, err := flyState()
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return strings.TrimSpace(string(data)), err
}

func fly(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "fly", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if errors.Is(err, exec.ErrNotFound) {
		return nil, errors.New("the fly command is not installed; see https://fly.io/docs/flyctl/install")
	}
	if err != nil {
		return nil, fmt.Errorf("fly %s: %w: %s", strings.Join(args[:min(2, len(args))], " "), err, bytes.TrimSpace(append(out, stderr.Bytes()...)))
	}
	return out, nil
}

func (f Fly) app(ctx context.Context) (string, error) {
	app, err := flyApp()
	if err != nil || app != "" {
		return app, err
	}
	var id [4]byte
	_, _ = rand.Read(id[:])
	app = "simbox-" + hex.EncodeToString(id[:])
	file, err := flyState()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return "", err
	}
	// Written first: an app that nobody remembers could not be removed.
	if err := os.WriteFile(file, []byte(app+"\n"), 0o600); err != nil {
		return "", err
	}
	if _, err := fly(ctx, "apps", "create", app, "--org", cmp.Or(f.Org, "personal")); err != nil {
		os.Remove(file)
		return "", err
	}
	return app, nil
}

type flyMachine struct {
	ID     string `json:"id"`
	State  string `json:"state"`
	Config struct {
		Metadata map[string]string `json:"metadata"`
	} `json:"config"`
}

func flyMachines(ctx context.Context, app string) ([]flyMachine, error) {
	out, err := fly(ctx, "machine", "list", "--json", "-a", app)
	if err != nil {
		return nil, err
	}
	var all, ours []flyMachine
	if err := json.Unmarshal(out, &all); err != nil {
		return nil, fmt.Errorf("fly machine list: %w", err)
	}
	for _, m := range all {
		if m.Config.Metadata[flyMark] != "" && m.State != "destroyed" && m.State != "destroying" {
			ours = append(ours, m)
		}
	}
	return ours, nil
}

func (f Fly) machine(app, id, name string) *machine {
	return &machine{
		label: "fly machine " + name,
		shell: func(script string) []string {
			return []string{"fly", "ssh", "console", "-q", "-a", app, "--machine", id, "-C", "sh -c " + strconv.Quote(script)}
		},
		upload: func(ctx context.Context, from, to string) error {
			_, err := fly(ctx, "ssh", "sftp", "put", from, to, "-q", "-a", app, "--machine", id)
			return err
		},
	}
}

func (f Fly) Create(ctx context.Context, name string, ttl time.Duration, progress func(string)) (VM, error) {
	app, err := f.app(ctx)
	if err != nil {
		return nil, err
	}
	all, err := flyMachines(ctx, app)
	if err != nil {
		return nil, err
	}
	for _, m := range all {
		if m.Config.Metadata[flyMark] == name && m.State == "started" {
			vm := f.machine(app, m.ID, name)
			return vm, vm.install(ctx, progress)
		}
	}
	if ttl < time.Minute {
		return nil, errors.New("a Fly Machine needs a TTL of at least a minute")
	}
	// Compiled first, so that a mistake there costs nothing. Fly Machines have
	// this processor.
	if _, err := helper(ctx, "amd64"); err != nil {
		return nil, err
	}
	if progress != nil {
		progress("creating a Fly Machine in " + app)
	}
	_, err = fly(ctx, "machine", "run", flyImage, "-a", app, "--detach",
		"--region", cmp.Or(f.Region, "iad"), "--vm-size", cmp.Or(f.Size, "shared-cpu-2x"), "--vm-memory", strconv.Itoa(cmp.Or(f.Memory, 2048)),
		// Its main process is the timer, and a Machine whose main process
		// ended is destroyed.
		"--rm", "--restart", "no", "--entrypoint", "sleep",
		"--metadata", flyMark+"="+name, "--metadata", "simbox_expires="+strconv.FormatInt(time.Now().Add(ttl).Unix(), 10),
		"--", strconv.Itoa(int(ttl.Seconds())))
	if err != nil {
		return nil, err
	}
	// SSH answers a moment after the Machine has started. sftp does not
	// replace files, so leftovers of a failed copy would be in the way.
	for deadline := time.Now().Add(2 * time.Minute); ; {
		all, err := flyMachines(ctx, app)
		if err != nil {
			return nil, err
		}
		for _, m := range all {
			if m.Config.Metadata[flyMark] != name || m.State != "started" {
				continue
			}
			vm := f.machine(app, m.ID, name)
			if _, err = vm.run(ctx, "rm -f /tmp/simbox-*"); err != nil {
				continue
			}
			if err = vm.install(ctx, progress); err == nil {
				return vm, nil
			}
		}
		if time.Now().After(deadline) {
			return nil, errors.Join(errors.New("the Fly Machine did not start in time"), err, f.Destroy(ctx, name))
		}
		select {
		case <-ctx.Done():
			return nil, errors.Join(ctx.Err(), f.Destroy(context.WithoutCancel(ctx), name))
		case <-time.After(time.Second):
		}
	}
}

func (f Fly) Find(ctx context.Context, name string) (VM, error) {
	app, err := flyApp()
	if err != nil {
		return nil, err
	}
	if app != "" {
		all, err := flyMachines(ctx, app)
		if err != nil {
			return nil, err
		}
		for _, m := range all {
			if m.Config.Metadata[flyMark] == name {
				return f.machine(app, m.ID, name), nil
			}
		}
	}
	return nil, fmt.Errorf("fly: %w: %s", errNone, name)
}

func (f Fly) List(ctx context.Context) ([]Entry, error) {
	app, err := flyApp()
	if err != nil || app == "" {
		return nil, err
	}
	all, err := flyMachines(ctx, app)
	var list []Entry
	for _, m := range all {
		e := Entry{Name: m.Config.Metadata[flyMark], Provider: "fly", ID: app + "/" + m.ID, State: m.State}
		if n, err := strconv.ParseInt(m.Config.Metadata["simbox_expires"], 10, 64); err == nil {
			e.Expires = time.Unix(n, 0)
		}
		list = append(list, e)
	}
	return list, err
}

func (f Fly) Destroy(ctx context.Context, name string) error {
	app, err := flyApp()
	if err != nil {
		return err
	}
	if app == "" {
		return fmt.Errorf("fly: %w: %s", errNone, name)
	}
	all, err := flyMachines(ctx, app)
	if err != nil {
		return err
	}
	found := false
	for _, m := range all {
		if m.Config.Metadata[flyMark] == name {
			found = true
			if _, err := fly(ctx, "machine", "destroy", m.ID, "--force", "-a", app); err != nil {
				return err
			}
		}
	}
	if !found {
		return fmt.Errorf("fly: %w: %s", errNone, name)
	}
	return nil
}

// RemoveApp destroys the app and everything in it. It refuses while the app
// has Machines that this tool did not create.
func (f Fly) RemoveApp(ctx context.Context) error {
	app, err := flyApp()
	if err != nil || app == "" {
		return err
	}
	out, err := fly(ctx, "machine", "list", "--json", "-a", app)
	if err != nil {
		return err
	}
	var all []flyMachine
	if err := json.Unmarshal(out, &all); err != nil {
		return err
	}
	for _, m := range all {
		if m.Config.Metadata[flyMark] == "" && m.State != "destroyed" {
			return fmt.Errorf("app %s has a Machine that simbox did not create: %s", app, m.ID)
		}
	}
	if _, err := fly(ctx, "apps", "destroy", app, "--yes"); err != nil {
		return err
	}
	file, err := flyState()
	if err != nil {
		return err
	}
	return os.Remove(file)
}
