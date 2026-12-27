package box

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/TrunchbullCI/sandspec/backend"
)

// verify reads back from the kernel what applies to the process that is about
// to become the command. It reports only what it could confirm.
func (b *box) verify() ([]backend.Protection, error) {
	proc := fmt.Sprintf("/proc/%d", b.cmd.Process.Pid)
	status, err := readStatus(proc + "/status")
	if err != nil {
		return nil, err
	}
	mounts, err := readMounts(proc + "/mountinfo")
	if err != nil {
		return nil, err
	}
	checks := []struct {
		name  string
		check func() (string, error)
	}{
		{backend.Filesystem, func() (string, error) { return b.verifyFilesystem(proc, mounts) }},
		{backend.Processes, func() (string, error) {
			if status["NSpid"] == "" || !strings.HasSuffix(status["NSpid"], "\t1") {
				return "", fmt.Errorf("it is not the first process of its own namespace (NSpid %q)", status["NSpid"])
			}
			return "own PID namespace", separate(proc, "pid")
		}},
		{backend.Network, func() (string, error) { return b.verifyNetwork(proc) }},
		{backend.IPC, func() (string, error) { return "own IPC namespace", separate(proc, "ipc") }},
		{backend.Hostname, func() (string, error) { return "own UTS namespace", separate(proc, "uts") }},
		{backend.User, func() (string, error) {
			want := strings.Join(slices.Repeat([]string{strconv.Itoa(b.uid)}, 4), "\t")
			if status["Uid"] != want || status["Gid"] != want || status["Groups"] != "" {
				return "", fmt.Errorf("uid %q gid %q groups %q", status["Uid"], status["Gid"], status["Groups"])
			}
			return fmt.Sprintf("unprivileged user %d", b.uid), nil
		}},
		{backend.Capabilities, func() (string, error) {
			for _, set := range []string{"CapInh", "CapPrm", "CapEff", "CapBnd", "CapAmb"} {
				if strings.Trim(status[set], "0") != "" || status[set] == "" {
					return "", fmt.Errorf("%s is %q", set, status[set])
				}
			}
			return "none, and none can be gained", nil
		}},
		{backend.NoNewPrivs, func() (string, error) {
			return "set", expect("NoNewPrivs", status["NoNewPrivs"], "1")
		}},
		{backend.Syscalls, func() (string, error) {
			return "seccomp allowlist", expect("Seccomp", status["Seccomp"], "2")
		}},
		{backend.Memory, func() (string, error) { return b.verifyMemory(proc) }},
		{backend.ProcessLimit, func() (string, error) {
			want := strconv.Itoa(b.spec.Limits.Processes)
			return want + " processes and threads", b.cgroup.expect("pids.max", want)
		}},
		{backend.CPU, func() (string, error) { return b.verifyCPU(proc) }},
		{backend.Disk, func() (string, error) { return b.verifyDisk(mounts) }},
		{backend.Cleanup, func() (string, error) {
			_, err := os.Stat(b.cgroup.file("cgroup.kill"))
			return "the whole cgroup is killed at the end", err
		}},
	}
	var got []backend.Protection
	for _, c := range checks {
		detail, err := c.check()
		if err != nil {
			return nil, protectionError(c.name, fmt.Errorf("could not confirm it: %w", err))
		}
		got = append(got, backend.Protection{Name: c.name, Detail: detail})
	}
	return got, nil
}

func expect(what, got, want string) error {
	if got != want {
		return fmt.Errorf("%s is %q, want %q", what, got, want)
	}
	return nil
}

func readStatus(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	status := map[string]string{}
	for line := range strings.Lines(string(data)) {
		k, v, _ := strings.Cut(line, ":")
		status[k] = strings.TrimSpace(v)
	}
	return status, nil
}

// separate confirms that a namespace is not the helper's own.
func separate(proc, kind string) error {
	theirs, err := os.Readlink(proc + "/ns/" + kind)
	if err != nil {
		return err
	}
	ours, err := os.Readlink("/proc/self/ns/" + kind)
	if err != nil {
		return err
	}
	if theirs == ours {
		return fmt.Errorf("it shares the %s namespace of the host", kind)
	}
	return nil
}

type mountInfo struct {
	path, kind, options, super string
}

func (m mountInfo) has(option string) bool {
	return slices.Contains(strings.Split(m.options, ","), option)
}

func readMounts(path string) ([]mountInfo, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var mounts []mountInfo
	for line := range strings.Lines(string(data)) {
		before, after, _ := strings.Cut(line, " - ")
		f, g := strings.Fields(before), strings.Fields(after)
		if len(f) < 6 || len(g) < 3 {
			return nil, fmt.Errorf("unexpected mountinfo line %q", line)
		}
		mounts = append(mounts, mountInfo{path: f[4], options: f[5], kind: g[0], super: g[2]})
	}
	return mounts, nil
}

func (b *box) verifyFilesystem(proc string, mounts []mountInfo) (string, error) {
	if err := separate(proc, "mnt"); err != nil {
		return "", err
	}
	if len(mounts) == 0 || mounts[0].path != "/" || mounts[0].kind != "overlay" {
		return "", errors.New("the root is not the sandbox's own overlay")
	}
	covered := map[string]bool{}
	for _, m := range mounts {
		covered[m.path] = true
		writable := slices.Contains(b.spec.Write, m.path)
		// Writing to /proc and the five device files is up to the kernel,
		// which refuses an unprivileged user anything that matters.
		special := m.path == "/proc" || strings.HasPrefix(m.path, "/dev/")
		if !m.has("ro") && !writable && !special {
			return "", fmt.Errorf("%s is writable", m.path)
		}
	}
	for _, hidden := range b.spec.Hide {
		if !covered[hidden] {
			return "", fmt.Errorf("private path %s is not covered", hidden)
		}
	}
	detail := "own root, read-only"
	if len(b.spec.Write) > 0 {
		detail += " except " + strings.Join(b.spec.Write, " ")
	}
	if len(b.spec.Hide) > 0 {
		detail += "; hidden: " + strings.Join(b.spec.Hide, " ")
	}
	return detail, nil
}

func (b *box) verifyNetwork(proc string) (string, error) {
	if err := separate(proc, "net"); err != nil {
		return "", err
	}
	data, err := os.ReadFile(proc + "/net/dev")
	if err != nil {
		return "", err
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	for _, line := range lines[min(2, len(lines)):] {
		name, _, _ := strings.Cut(strings.TrimSpace(line), ":")
		// Some kernels add inactive tunnel devices to every namespace.
		// They have no address and only privileged users can set them up.
		if name != "lo" {
			flags, err := b.interfaceFlags(name)
			if err != nil || flags&1 != 0 {
				return "", fmt.Errorf("interface %s is active: %v", name, err)
			}
		}
	}
	routes, err := os.ReadFile(proc + "/net/route")
	if err == nil && strings.Count(strings.TrimSpace(string(routes)), "\n") > 0 {
		return "", errors.New("it has a network route")
	}
	if len(b.spec.Connect) == 0 {
		return "no network", nil
	}
	var to []string
	for _, e := range b.spec.Connect {
		to = append(to, fmt.Sprintf("%s:%d", e.Host, e.Port))
	}
	return "no network except " + strings.Join(to, " "), nil
}

func (b *box) verifyMemory(proc string) (string, error) {
	data, err := os.ReadFile(proc + "/cgroup")
	if err != nil {
		return "", err
	}
	if !strings.Contains(string(data), "0::"+b.cgroup.path+"\n") {
		return "", fmt.Errorf("it is in cgroup %q", strings.TrimSpace(string(data)))
	}
	got, err := os.ReadFile(b.cgroup.file("memory.max"))
	if err != nil {
		return "", err
	}
	limit, err := strconv.ParseInt(strings.TrimSpace(string(got)), 10, 64)
	// The kernel rounds down to whole pages.
	if err != nil || limit > b.spec.Limits.Memory || limit < b.spec.Limits.Memory-int64(os.Getpagesize()) {
		return "", fmt.Errorf("memory.max is %q, want %d", strings.TrimSpace(string(got)), b.spec.Limits.Memory)
	}
	if hasSwap() {
		if err := b.cgroup.expect("memory.swap.max", "0"); err != nil {
			return "", err
		}
	}
	return size(b.spec.Limits.Memory) + ", no swap", nil
}

func (b *box) verifyCPU(proc string) (string, error) {
	detail := fmt.Sprintf("%g CPUs", b.spec.Limits.CPUs)
	quota := cpuQuota(b.spec.Limits.CPUs)
	if b.cgroup.fs.cpuV1 == "" {
		return detail, b.cgroup.expect("cpu.max", fmt.Sprintf("%d %d", quota, cpuPeriod))
	}
	member, err := os.ReadFile(proc + "/cgroup")
	if err != nil {
		return "", err
	}
	inside := false
	for line := range strings.Lines(string(member)) {
		f := strings.SplitN(strings.TrimSpace(line), ":", 3)
		if len(f) == 3 && slices.Contains(strings.Split(f[1], ","), "cpu") {
			inside = f[2] == b.cgroup.path
		}
	}
	if !inside {
		return "", errors.New("it is not in its cgroup v1 CPU group")
	}
	for name, want := range map[string]int64{"cpu.cfs_quota_us": quota, "cpu.cfs_period_us": cpuPeriod} {
		got, err := os.ReadFile(filepath.Join(b.cgroup.fs.cpuV1, b.cgroup.path, name))
		if err != nil {
			return "", err
		}
		if err := expect(name, strings.TrimSpace(string(got)), strconv.FormatInt(want, 10)); err != nil {
			return "", err
		}
	}
	return detail + " (cgroup v1)", nil
}

func (b *box) verifyDisk(mounts []mountInfo) (string, error) {
	for _, w := range b.spec.Write {
		i := slices.IndexFunc(mounts, func(m mountInfo) bool { return m.path == w })
		if i < 0 || mounts[i].kind != "tmpfs" || !mounts[i].has("nosuid") || !mounts[i].has("nodev") {
			return "", fmt.Errorf("%s is not its own filesystem", w)
		}
		text := ""
		for option := range strings.SplitSeq(mounts[i].super, ",") {
			if v, ok := strings.CutPrefix(option, "size="); ok {
				text = v
			}
		}
		kib, err := strconv.ParseInt(strings.TrimSuffix(text, "k"), 10, 64)
		want := b.spec.Limits.Disk
		if err != nil || math.Abs(float64(kib*1024-want)) > float64(os.Getpagesize()) {
			return "", fmt.Errorf("%s has size %q, want %d", w, cmp.Or(text, "none"), want)
		}
	}
	if len(b.spec.Write) == 0 {
		return "nothing is writable", nil
	}
	return size(b.spec.Limits.Disk) + " for each writable path", nil
}

func size(n int64) string {
	if n%(1<<20) == 0 {
		return fmt.Sprintf("%d MiB", n>>20)
	}
	return fmt.Sprintf("%d bytes", n)
}
