package box

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/containerd/cgroups/v3/cgroup2"
	"golang.org/x/sys/unix"

	"github.com/TrunchbullCI/sandspec/backend"
)

const cgroupRoot = "/simbox"

// cgroupFS says where the kernel's cgroup controllers are. Memory and process
// limits need cgroup v2. The CPU limit also works with v1, because some
// machines, such as Fly Machines, hold that controller there.
type cgroupFS struct {
	v2          string
	controllers []string // of v2
	cpuV1       string   // set only when v2 lacks the CPU controller
}

type v1Mount struct {
	path        string
	controllers []string
}

func cgroupMounts() (v2 []string, v1 []v1Mount, err error) {
	mounts, err := readMounts("/proc/self/mountinfo")
	if err != nil {
		return nil, nil, err
	}
	for _, m := range mounts {
		switch m.kind {
		case "cgroup2":
			v2 = append(v2, m.path)
		case "cgroup":
			v1 = append(v1, v1Mount{m.path, strings.Split(m.super, ",")})
		}
	}
	return v2, v1, nil
}

func findCgroups() (*cgroupFS, error) {
	v2, v1, err := cgroupMounts()
	if err != nil {
		return nil, err
	}
	if len(v2) == 0 {
		return nil, errors.New("cgroup v2 is not mounted")
	}
	// The last mount is the visible one if several share a path.
	c := &cgroupFS{v2: v2[len(v2)-1]}
	data, err := os.ReadFile(filepath.Join(c.v2, "cgroup.controllers"))
	if err != nil {
		return nil, err
	}
	c.controllers = strings.Fields(string(data))
	for _, name := range []string{"memory", "pids"} {
		if !slices.Contains(c.controllers, name) {
			return nil, fmt.Errorf("cgroup v2 does not have the %q controller", name)
		}
	}
	if slices.Contains(c.controllers, "cpu") {
		return c, nil
	}
	for _, m := range v1 {
		if slices.Contains(m.controllers, "cpu") {
			c.cpuV1 = m.path
			return c, nil
		}
	}
	return nil, errors.New("neither cgroup v2 nor v1 has the \"cpu\" controller")
}

// Prepare moves the memory and process controllers from cgroup v1 to v2, for
// machines that boot with both. It changes the whole machine until the next
// boot, so it only runs when asked, and it refuses to take a controller that
// something else is using.
func Prepare() (string, error) {
	if _, err := findCgroups(); err == nil {
		return "nothing to do", nil
	}
	v2, v1, err := cgroupMounts()
	if err != nil {
		return "", err
	}
	if len(v2) == 0 {
		if err := unix.Mount("none", "/sys/fs/cgroup", "cgroup2", noExtras|unix.MS_NOEXEC, ""); err != nil {
			return "", fmt.Errorf("mount cgroup v2: %w", err)
		}
	}
	groups, err := v1Groups()
	if err != nil {
		return "", err
	}
	var moved []string
	for _, m := range v1 {
		if !slices.Contains(m.controllers, "memory") && !slices.Contains(m.controllers, "pids") {
			continue
		}
		for _, name := range m.controllers {
			if groups[name] > 1 {
				return "", fmt.Errorf("the cgroup v1 %q controller is in use by %d groups", name, groups[name])
			}
		}
		if err := unix.Unmount(m.path, 0); err != nil {
			return "", fmt.Errorf("unmount %s: %w", m.path, err)
		}
		moved = append(moved, m.path)
	}
	// The kernel hands the controllers over a moment later.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		c, err := findCgroups()
		if err == nil {
			return fmt.Sprintf("unmounted %s; cgroup v2 at %s now has: %s", strings.Join(moved, " "), c.v2, strings.Join(c.controllers, " ")), nil
		}
		if time.Now().After(deadline) {
			return "", err
		}
	}
}

// v1Groups counts the cgroups of each controller, the root included.
func v1Groups() (map[string]int, error) {
	data, err := os.ReadFile("/proc/cgroups")
	if err != nil {
		return nil, err
	}
	groups := map[string]int{}
	for line := range strings.Lines(string(data)) {
		if f := strings.Fields(line); len(f) == 4 && f[0][0] != '#' {
			groups[f[0]], _ = strconv.Atoi(f[2])
		}
	}
	return groups, nil
}

// group is the cgroup of one helper. Its name starts with the helper's PID,
// so a later helper can remove what a killed one left behind.
type group struct {
	fs   *cgroupFS
	path string
}

// newGroup checks that the limits can be enforced at all.
func newGroup() (*group, error) {
	c, err := findCgroups()
	if err != nil {
		return nil, err
	}
	g := &group{c, fmt.Sprintf("%s/%d-%d", cgroupRoot, os.Getpid(), time.Now().UnixNano())}
	g.removeStale()
	return g, nil
}

func (g *group) removeStale() {
	entries, _ := os.ReadDir(filepath.Join(g.fs.v2, cgroupRoot))
	for _, e := range entries {
		pidText, _, _ := strings.Cut(e.Name(), "-")
		pid, err := strconv.Atoi(pidText)
		if !e.IsDir() || err != nil || syscall.Kill(pid, 0) == nil {
			continue
		}
		old := &group{g.fs, filepath.Join(cgroupRoot, e.Name())}
		boxes, _ := os.ReadDir(filepath.Join(g.fs.v2, old.path))
		for _, b := range boxes {
			if b.IsDir() {
				_ = (&cgroup{g.fs, filepath.Join(old.path, b.Name())}).remove()
			}
		}
		old.remove()
	}
}

func (g *group) remove() {
	os.Remove(filepath.Join(g.fs.v2, g.path))
	if g.fs.cpuV1 != "" {
		os.Remove(filepath.Join(g.fs.cpuV1, g.path))
	}
}

func hasSwap() bool {
	data, err := os.ReadFile("/proc/swaps")
	return err == nil && bytes.Count(data, []byte("\n")) > 1
}

const cpuPeriod = 100_000

func cpuQuota(cpus float64) int64 { return max(int64(cpus*cpuPeriod), 1000) }

// cgroup holds one sandbox.
type cgroup struct {
	fs   *cgroupFS
	path string
}

// create returns the cgroup even after an error, so the caller can remove it.
func (g *group) create(id int, l backend.Limits) (*cgroup, error) {
	c := &cgroup{g.fs, fmt.Sprintf("%s/%d", g.path, id)}
	together := true
	r := &cgroup2.Resources{
		Memory: &cgroup2.Memory{Max: &l.Memory, OOMGroup: &together},
		Pids:   &cgroup2.Pids{Max: int64(l.Processes)},
	}
	if hasSwap() {
		r.Memory.Swap = new(int64)
	}
	quota, period := cpuQuota(l.CPUs), uint64(cpuPeriod)
	if g.fs.cpuV1 == "" {
		r.CPU = &cgroup2.CPU{Max: cgroup2.NewCPUMax(&quota, &period)}
	}
	if _, err := cgroup2.NewManager(g.fs.v2, c.path, r); err != nil {
		return c, protectionError(backend.Memory, fmt.Errorf("create cgroup: %w", err))
	}
	if g.fs.cpuV1 == "" {
		return c, nil
	}
	dir := filepath.Join(g.fs.cpuV1, c.path)
	if err := errors.Join(
		os.MkdirAll(dir, 0o755),
		os.WriteFile(filepath.Join(dir, "cpu.cfs_period_us"), []byte(strconv.Itoa(cpuPeriod)), 0),
		os.WriteFile(filepath.Join(dir, "cpu.cfs_quota_us"), []byte(strconv.FormatInt(quota, 10)), 0),
	); err != nil {
		return c, protectionError(backend.CPU, err)
	}
	return c, nil
}

// add puts a process that was started in the v2 cgroup under the v1 CPU limit
// too, if that is where the controller is.
func (c *cgroup) add(pid int) error {
	if c.fs.cpuV1 == "" {
		return nil
	}
	return os.WriteFile(filepath.Join(c.fs.cpuV1, c.path, "cgroup.procs"), []byte(strconv.Itoa(pid)), 0)
}

func (c *cgroup) file(name string) string { return filepath.Join(c.fs.v2, c.path, name) }

// expect compares a setting with what it should be.
func (c *cgroup) expect(name, want string) error {
	got, err := os.ReadFile(c.file(name))
	if err != nil {
		return err
	}
	return expect(name, strings.TrimSpace(string(got)), want)
}

func (c *cgroup) kill() error {
	err := os.WriteFile(c.file("cgroup.kill"), []byte("1"), 0)
	if err != nil {
		return fmt.Errorf("kill cgroup: %w", err)
	}
	return nil
}

// remove kills everything in the cgroup and confirms that nothing is left.
func (c *cgroup) remove() error {
	dirs := []string{filepath.Join(c.fs.v2, c.path)}
	if c.fs.cpuV1 != "" {
		dirs = append(dirs, filepath.Join(c.fs.cpuV1, c.path))
	}
	if _, err := os.Stat(dirs[0]); err == nil {
		if err := c.kill(); err != nil {
			return err
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for _, dir := range dirs {
		for {
			removeNested(dir)
			err := os.Remove(dir)
			if err == nil || errors.Is(err, os.ErrNotExist) {
				break
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("processes survived in %s: %w", dir, err)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	return nil
}

// removeNested removes the groups that systemd or a command made inside.
func removeNested(dir string) {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.IsDir() {
			removeNested(filepath.Join(dir, e.Name()))
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// child makes a group under this one, without limits of its own.
func (c *cgroup) child(name string) (*cgroup, error) {
	n := &cgroup{c.fs, filepath.Join(c.path, name)}
	err := os.Mkdir(n.file(""), 0o755)
	if c.fs.cpuV1 != "" {
		err = errors.Join(err, os.Mkdir(filepath.Join(c.fs.cpuV1, n.path), 0o755))
	}
	return n, err
}

// share lets systemd and commands split the limits of this group further.
func (c *cgroup) share() error {
	controllers := "+memory +pids"
	if c.fs.cpuV1 == "" {
		controllers += " +cpu"
	}
	return errors.Join(
		// One greedy process must not take the whole sandbox with it.
		os.WriteFile(c.file("memory.oom.group"), []byte("0"), 0),
		os.WriteFile(c.file("cgroup.subtree_control"), []byte(controllers), 0),
	)
}

func (c *cgroup) freeze(frozen bool) error {
	value := "0"
	if frozen {
		value = "1"
	}
	if err := os.WriteFile(c.file("cgroup.freeze"), []byte(value), 0); err != nil {
		return err
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		events, err := os.ReadFile(c.file("cgroup.events"))
		if err != nil || bytes.Contains(events, []byte("frozen "+value+"\n")) {
			return err
		}
		if time.Now().After(deadline) {
			return errors.New("the sandbox did not freeze in time")
		}
	}
}

func (c *cgroup) outOfMemory() bool {
	data, _ := os.ReadFile(c.file("memory.events"))
	for line := range strings.Lines(string(data)) {
		if f := strings.Fields(line); len(f) == 2 && f[0] == "oom_kill" {
			return f[1] != "0"
		}
	}
	return false
}
