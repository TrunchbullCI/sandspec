package box

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"example.com/simulation-go/internal/wire"
	"example.com/simulation-go/sandbox"
)

// Check is one line of a doctor report.
type Check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Info   bool   `json:"info,omitempty"` // not needed to run
	Detail string `json:"detail"`
	Fix    string `json:"fix,omitempty"`
}

// Doctor checks what the sandbox needs, then starts a real one.
func Doctor() []Check {
	var checks []Check
	add := func(name string, ok bool, detail, fix string) {
		if ok {
			fix = ""
		}
		checks = append(checks, Check{Name: name, OK: ok, Detail: detail, Fix: fix})
	}
	var uts unix.Utsname
	_ = unix.Uname(&uts)
	add("kernel", true, fmt.Sprintf("Linux %s, %s, %d CPUs", unix.ByteSliceToString(uts.Release[:]), runtime.GOARCH, runtime.NumCPU()), "")
	add("root", os.Geteuid() == 0, fmt.Sprintf("running as user %d", os.Geteuid()), "run the helper as root, for example with sudo")

	available, err := controllers()
	var missing []string
	for _, name := range []string{"cpu", "memory", "pids"} {
		if !slices.Contains(available, name) {
			missing = append(missing, name)
		}
	}
	switch {
	case err != nil:
		add("cgroup v2", false, err.Error(), "mount it: mount -t cgroup2 none "+cgroupMount)
	case len(missing) > 0:
		add("cgroup v2", false, "missing controllers: "+strings.Join(missing, " "),
			"if cgroup v1 holds them, unmount the v1 hierarchies or boot with cgroup_no_v1=all")
	default:
		add("cgroup v2", true, "controllers: "+strings.Join(available, " "), "")
	}

	// Asking for the filesystem loads its module. The mount itself fails.
	_ = unix.Mount("overlay", "/", "overlay", 0, "")
	filesystems, _ := os.ReadFile("/proc/filesystems")
	add("overlay", bytes.Contains(filesystems, []byte("\toverlay\n")), "overlay filesystem in the kernel", "use a kernel with CONFIG_OVERLAY_FS, or install its module")
	actions, err := os.ReadFile("/proc/sys/kernel/seccomp/actions_avail")
	add("seccomp", err == nil && bytes.Contains(actions, []byte("errno")), "system call filters in the kernel", "use a kernel with CONFIG_SECCOMP_FILTER")

	if slices.ContainsFunc(checks, func(c Check) bool { return !c.OK }) {
		add("test sandbox", false, "skipped", "fix the problems above first")
	} else {
		began := time.Now()
		enforced, err := selfTest()
		if err != nil {
			add("test sandbox", false, err.Error(), "the reason names what this machine is missing")
		} else {
			add("test sandbox", true, fmt.Sprintf("started, probed and removed in %s", time.Since(began).Round(time.Millisecond)), "")
			for _, p := range enforced {
				add("  "+p.Name, true, p.Detail, "")
			}
		}
	}
	info := func(name string, ok bool, yes, no string) {
		detail := no
		if ok {
			detail = yes
		}
		checks = append(checks, Check{Name: name, OK: true, Info: true, Detail: detail})
	}
	lsm, _ := os.ReadFile("/sys/kernel/security/lsm")
	info("landlock", bytes.Contains(lsm, []byte("landlock")), "present, not used", "absent, not needed")
	_, err = os.Stat("/dev/kvm")
	info("kvm", err == nil, "present, not used", "absent, not needed")
	return checks
}

// selfTest runs Probe in a sandbox that contains nothing but this binary.
func selfTest() ([]sandbox.Protection, error) {
	root, err := os.MkdirTemp("", "simbox-doctor-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(root)
	if err := os.Chmod(root, 0o755); err != nil {
		return nil, err
	}
	self, err := os.ReadFile("/proc/self/exe")
	if err != nil {
		return nil, err
	}
	spec, err := json.Marshal(sandbox.Spec{
		Name: "doctor", RootFS: root, Command: []string{"/probe", "probe"},
		Files: []sandbox.File{{Path: "/probe", Data: self, Executable: true}},
		Write: []string{"/work"}, Limits: sandbox.Limits{Memory: 128 << 20, CPUs: 1, Processes: 32, Disk: 1 << 20},
	})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/proc/self/exe", "serve")
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	enforced, err := followProbe(in, out, spec)
	in.Close()
	io.Copy(io.Discard, out)
	return enforced, errors.Join(err, cmd.Wait())
}

func followProbe(in io.Writer, out io.Reader, spec []byte) (enforced []sandbox.Protection, err error) {
	if err := json.NewEncoder(in).Encode(wire.Request{ID: 1, Op: wire.Start, Spec: spec}); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(out)
	var printed []byte
	for {
		var e wire.Event
		if err := dec.Decode(&e); err != nil {
			return nil, fmt.Errorf("the helper stopped: %w", err)
		}
		switch e.Type {
		case wire.Failed:
			if e.Protection != "" {
				return nil, &sandbox.UnavailableError{Protection: e.Protection, Reason: e.Error}
			}
			return nil, errors.New(e.Error)
		case wire.Started:
			if err := json.Unmarshal(e.Enforced, &enforced); err != nil {
				return nil, err
			}
		case wire.Output, wire.Errors:
			printed = append(printed, e.Data...)
		case wire.Exited:
			if text := strings.TrimSpace(string(printed)); text != "confined" {
				return nil, fmt.Errorf("the probe got through: %q", text)
			}
			return enforced, nil
		}
	}
}

// Probe runs inside the test sandbox and prints "confined" if nothing it
// tries works.
func Probe() {
	var broken []string
	try := func(what string, err error) {
		if err == nil {
			broken = append(broken, what)
		}
	}
	try("write to the root", os.WriteFile("/escape", nil, 0o600))
	try("mount", unix.Mount("tmpfs", "/work", "tmpfs", 0, ""))
	try("new user namespace", unix.Unshare(unix.CLONE_NEWUSER))
	try("become root", unix.Setuid(0))
	entries, err := os.ReadDir("/proc")
	for _, e := range entries {
		if name := e.Name(); name[0] >= '0' && name[0] <= '9' && name != "1" {
			broken = append(broken, "see process "+name)
		}
	}
	if err != nil {
		broken = append(broken, "no /proc")
	}
	if err := os.WriteFile(filepath.Join("/work", "file"), make([]byte, 2<<20), 0o600); err == nil {
		broken = append(broken, "write past the disk limit")
	}
	if len(broken) > 0 {
		fmt.Println(strings.Join(broken, ", "))
		return
	}
	fmt.Println("confined")
}
