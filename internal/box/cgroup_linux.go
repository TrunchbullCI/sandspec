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

	"example.com/simulation-go/sandbox"
)

const (
	cgroupMount = "/sys/fs/cgroup"
	cgroupRoot  = "/simbox"
)

// group is the cgroup of one helper. Its name starts with the helper's PID,
// so a later helper can remove what a killed one left behind.
type group struct{ path string }

func controllers() ([]string, error) {
	data, err := os.ReadFile(filepath.Join(cgroupMount, "cgroup.controllers"))
	if err != nil {
		return nil, fmt.Errorf("cgroup v2 is not mounted at %s", cgroupMount)
	}
	return strings.Fields(string(data)), nil
}

// newGroup checks that the limits can be enforced at all.
func newGroup() (*group, error) {
	available, err := controllers()
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"cpu", "memory", "pids"} {
		if !slices.Contains(available, name) {
			return nil, fmt.Errorf("the cgroup v2 %q controller is not available, only: %s", name, strings.Join(available, " "))
		}
	}
	removeStale()
	return &group{fmt.Sprintf("%s/%d-%d", cgroupRoot, os.Getpid(), time.Now().UnixNano())}, nil
}

func removeStale() {
	entries, _ := os.ReadDir(filepath.Join(cgroupMount, cgroupRoot))
	for _, e := range entries {
		pidText, _, _ := strings.Cut(e.Name(), "-")
		pid, err := strconv.Atoi(pidText)
		if !e.IsDir() || err != nil || syscall.Kill(pid, 0) == nil {
			continue
		}
		path := filepath.Join(cgroupRoot, e.Name())
		boxes, _ := os.ReadDir(filepath.Join(cgroupMount, path))
		for _, b := range boxes {
			if b.IsDir() {
				_ = removeCgroup(filepath.Join(path, b.Name()))
			}
		}
		os.Remove(filepath.Join(cgroupMount, path))
	}
}

func (g *group) remove() { os.Remove(filepath.Join(cgroupMount, g.path)) }

func hasSwap() bool {
	data, err := os.ReadFile("/proc/swaps")
	return err == nil && bytes.Count(data, []byte("\n")) > 1
}

const cpuPeriod = 100_000

func cpuQuota(cpus float64) int64 { return max(int64(cpus*cpuPeriod), 1000) }

func (g *group) create(id int, l sandbox.Limits) (path string, err error) {
	pids, quota, period := int64(l.Processes), cpuQuota(l.CPUs), uint64(cpuPeriod)
	together := true
	memory := &cgroup2.Memory{Max: &l.Memory, OOMGroup: &together}
	if hasSwap() {
		memory.Swap = new(int64)
	}
	path = fmt.Sprintf("%s/%d", g.path, id)
	_, err = cgroup2.NewManager(cgroupMount, path, &cgroup2.Resources{
		CPU:    &cgroup2.CPU{Max: cgroup2.NewCPUMax(&quota, &period)},
		Memory: memory,
		Pids:   &cgroup2.Pids{Max: pids},
	})
	return path, err
}

// removeCgroup kills everything in a cgroup and confirms that nothing is
// left.
func removeCgroup(path string) error {
	full := filepath.Join(cgroupMount, path)
	if _, err := os.Stat(full); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := os.WriteFile(filepath.Join(full, "cgroup.kill"), []byte("1"), 0); err != nil {
		return fmt.Errorf("kill cgroup: %w", err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		err := os.Remove(full)
		if err == nil || errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("processes survived in %s: %w", full, err)
		}
	}
}

func outOfMemory(path string) bool {
	data, _ := os.ReadFile(filepath.Join(cgroupMount, path, "memory.events"))
	for line := range strings.Lines(string(data)) {
		if f := strings.Fields(line); len(f) == 2 && f[0] == "oom_kill" {
			return f[1] != "0"
		}
	}
	return false
}
