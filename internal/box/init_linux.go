package box

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/TrunchbullCI/sandspec/backend"
)

// Init runs as the first process of a new sandbox, still as root. It builds
// the sandbox from inside, gives up every privilege, and becomes the command.
func Init() {
	runtime.LockOSThread()
	control := os.NewFile(3, "control")
	enc := json.NewEncoder(control)
	in := bufio.NewReader(control)
	fail := func(err error) {
		m := stage{Error: err.Error()}
		var unavailable *backend.UnavailableError
		if errors.As(err, &unavailable) {
			m.Protection, m.Error = unavailable.Protection, unavailable.Reason
		}
		_ = enc.Encode(m)
		os.Exit(1)
	}
	line, err := in.ReadBytes('\n')
	if err != nil {
		os.Exit(1)
	}
	var s setup
	if err := json.Unmarshal(line, &s); err != nil {
		fail(err)
	}
	report := func(name string) {
		_ = enc.Encode(stage{Name: name})
		if _, err := in.ReadByte(); err != nil {
			os.Exit(1)
		}
	}
	if err := s.build(); err != nil {
		fail(err)
	}
	report("mounted")
	argv0, env, err := s.command()
	if err != nil {
		fail(err)
	}
	if err := lockDown(s.UID, s.UID, nil, true); err != nil {
		fail(err)
	}
	report("ready")
	err = syscall.Exec(argv0, s.Spec.Command, env)
	fail(fmt.Errorf("run %s: %w", argv0, err))
}

type mount struct {
	source, target, kind string
	flags                uintptr
	data                 string
}

func (m mount) do() error {
	if err := unix.Mount(m.source, m.target, m.kind, m.flags, m.data); err != nil {
		return fmt.Errorf("mount %s on %s: %w", m.kind, m.target, err)
	}
	return nil
}

const noExtras = unix.MS_NOSUID | unix.MS_NODEV

// build creates the filesystem, moves into it, and brings up loopback.
func (s *setup) build() error {
	filesystem := func(err error) error { return protectionError(backend.Filesystem, err) }
	size := int64(4 << 20)
	for _, f := range s.Spec.Files {
		size += int64(len(f.Data)) + 4096
	}
	if err := (mount{"", "/", "", unix.MS_REC | unix.MS_PRIVATE, ""}).do(); err != nil {
		return filesystem(err)
	}
	if err := (mount{"tmpfs", stageDir, "tmpfs", noExtras, fmt.Sprintf("mode=0700,size=%d", size)}).do(); err != nil {
		return filesystem(err)
	}
	root := filepath.Join(stageDir, "root")
	upper, work, empty := filepath.Join(stageDir, "upper"), filepath.Join(stageDir, "work"), filepath.Join(stageDir, "empty")
	for _, dir := range []string{root, upper, work, empty} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			return err
		}
	}
	if strings.ContainsAny(s.Lower, ":,\\") {
		return fmt.Errorf("root filesystem path %q must not contain ':', ',' or '\\'", s.Lower)
	}
	overlay := fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s", s.Lower, upper, work)
	if err := (mount{"overlay", root, "overlay", noExtras, overlay}).do(); err != nil {
		return filesystem(err)
	}
	if err := s.populate(root); err != nil {
		return err
	}
	if err := (mount{"", root, "", unix.MS_REMOUNT | unix.MS_BIND | unix.MS_RDONLY | noExtras, ""}).do(); err != nil {
		return filesystem(err)
	}
	if err := s.hide(root, empty); err != nil {
		return err
	}
	if err := s.mountSystem(root); err != nil {
		return filesystem(err)
	}
	if err := s.mountWritable(root); err != nil {
		return protectionError(backend.Disk, err)
	}
	if err := unix.Chdir(root); err != nil {
		return err
	}
	if err := unix.PivotRoot(".", "."); err != nil {
		return filesystem(fmt.Errorf("pivot_root: %w", err))
	}
	if err := unix.Unmount(".", unix.MNT_DETACH); err != nil {
		return filesystem(fmt.Errorf("detach the old root: %w", err))
	}
	if err := unix.Chdir("/"); err != nil {
		return err
	}
	if err := unix.Sethostname([]byte(s.Spec.Name)); err != nil {
		return protectionError(backend.Hostname, err)
	}
	if err := loopback(s.Hosts); err != nil {
		return protectionError(backend.Network, err)
	}
	return nil
}

// under joins a sandbox path to root and makes sure no part of it is a
// symbolic link, so it cannot lead outside or somewhere unexpected.
func under(root, name string) (string, error) {
	full := root
	for part := range strings.SplitSeq(strings.Trim(path.Clean(name), "/"), "/") {
		full = filepath.Join(full, part)
		info, err := os.Lstat(full)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return "", fmt.Errorf("%s goes through the symbolic link %s; name the real path", name, strings.TrimPrefix(full, root))
		}
	}
	return full, nil
}

func makeDir(root, name string) (string, error) {
	full, err := under(root, name)
	if err != nil {
		return "", err
	}
	return full, os.MkdirAll(full, 0o755)
}

func inside(name, dir string) bool { return name == dir || strings.HasPrefix(name, dir+"/") }

func (s *setup) writable(name string) bool {
	return slices.ContainsFunc(s.Spec.Write, func(w string) bool { return inside(name, w) })
}

func writeFile(root string, f backend.File, uid int) error {
	dir, err := makeDir(root, path.Dir(f.Path))
	if err != nil {
		return err
	}
	full := filepath.Join(dir, path.Base(f.Path))
	if err := os.RemoveAll(full); err != nil {
		return err
	}
	mode := fs.FileMode(0o444)
	if f.Executable {
		mode = 0o555
	}
	if uid != 0 {
		mode |= 0o200
	}
	if err := os.WriteFile(full, f.Data, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(full, mode); err != nil {
		return err
	}
	return os.Chown(full, uid, uid)
}

// populate adds files and mount points while the root is still writable.
func (s *setup) populate(root string) error {
	for _, dir := range append([]string{"/proc", "/dev", "/etc"}, s.Spec.Write...) {
		if inside(dir, "/dev") && dir != "/dev" {
			continue
		}
		if _, err := makeDir(root, dir); err != nil {
			return err
		}
	}
	hosts := "127.0.0.1 localhost\n"
	for _, h := range s.Hosts {
		if h.Name != "" {
			hosts += h.IP + " " + h.Name + "\n"
		}
	}
	files := []backend.File{
		{Path: "/etc/hosts", Data: []byte(hosts)},
		{Path: "/etc/resolv.conf"},
		{Path: "/etc/hostname", Data: []byte(s.Spec.Name + "\n")},
	}
	// Many programs fail when their user has no name.
	for name, entry := range map[string]string{
		"/etc/passwd": fmt.Sprintf("sandbox:x:%d:%d::/:/bin/sh\n", s.UID, s.UID),
		"/etc/group":  fmt.Sprintf("sandbox:x:%d:\n", s.UID),
	} {
		full, err := under(root, name)
		if err != nil {
			return err
		}
		old, _ := os.ReadFile(full)
		if len(old) > 0 && old[len(old)-1] != '\n' {
			old = append(old, '\n')
		}
		files = append(files, backend.File{Path: name, Data: append(old, entry...)})
	}
	for _, f := range append(files, s.Spec.Files...) {
		if s.writable(f.Path) {
			continue
		}
		if err := writeFile(root, f, 0); err != nil {
			return err
		}
	}
	return nil
}

// hide covers private paths. A path that is not in the image is an error,
// because it is probably misspelled.
func (s *setup) hide(root, empty string) error {
	blank := filepath.Join(filepath.Dir(empty), "blank")
	if err := os.WriteFile(blank, nil, 0); err != nil {
		return err
	}
	if err := os.Chmod(empty, 0); err != nil {
		return err
	}
	for _, name := range s.Spec.Hide {
		full, err := under(root, name)
		if err != nil {
			return protectionError(backend.Filesystem, err)
		}
		info, err := os.Lstat(full)
		if err != nil {
			return protectionError(backend.Filesystem, fmt.Errorf("private path %s is not in the image", name))
		}
		cover := blank
		if info.IsDir() {
			cover = empty
		}
		if err := bindReadOnly(cover, full); err != nil {
			return protectionError(backend.Filesystem, err)
		}
	}
	return nil
}

func bindReadOnly(source, target string) error {
	if err := (mount{source, target, "", unix.MS_BIND, ""}).do(); err != nil {
		return err
	}
	return mount{"", target, "", unix.MS_REMOUNT | unix.MS_BIND | unix.MS_RDONLY | noExtras | unix.MS_NOEXEC, ""}.do()
}

func (s *setup) mountSystem(root string) error {
	proc, dev := filepath.Join(root, "proc"), filepath.Join(root, "dev")
	if err := (mount{"proc", proc, "proc", noExtras | unix.MS_NOEXEC, ""}).do(); err != nil {
		return err
	}
	for _, name := range []string{"sys", "irq", "bus", "fs", "sysrq-trigger"} {
		p := filepath.Join(proc, name)
		if _, err := os.Stat(p); err != nil {
			continue
		}
		if err := bindReadOnly(p, p); err != nil {
			return err
		}
	}
	for _, name := range []string{"kcore", "keys", "kallsyms", "kmsg", "timer_list", "sched_debug", "interrupts", "cmdline"} {
		p := filepath.Join(proc, name)
		if _, err := os.Stat(p); err != nil {
			continue
		}
		if err := bindReadOnly("/dev/null", p); err != nil {
			return err
		}
	}
	if err := (mount{"tmpfs", dev, "tmpfs", unix.MS_NOSUID | unix.MS_NOEXEC, "mode=0755,size=64k"}).do(); err != nil {
		return err
	}
	for _, name := range []string{"null", "zero", "full", "random", "urandom"} {
		target := filepath.Join(dev, name)
		if err := os.WriteFile(target, nil, 0o666); err != nil {
			return err
		}
		if err := (mount{"/dev/" + name, target, "", unix.MS_BIND, ""}).do(); err != nil {
			return err
		}
	}
	for name, target := range map[string]string{
		"fd": "/proc/self/fd", "stdin": "/proc/self/fd/0", "stdout": "/proc/self/fd/1", "stderr": "/proc/self/fd/2",
	} {
		if err := os.Symlink(target, filepath.Join(dev, name)); err != nil {
			return err
		}
	}
	if err := os.Mkdir(filepath.Join(dev, "shm"), 0o755); err != nil {
		return err
	}
	return mount{"", dev, "", unix.MS_REMOUNT | unix.MS_BIND | unix.MS_RDONLY | unix.MS_NOSUID | unix.MS_NOEXEC, ""}.do()
}

func (s *setup) mountWritable(root string) error {
	paths := slices.Sorted(slices.Values(s.Spec.Write))
	for i, name := range paths {
		if i > 0 && inside(name, paths[i-1]) {
			return fmt.Errorf("Write path %s is inside %s", name, paths[i-1])
		}
		full, err := under(root, name)
		if err != nil {
			return err
		}
		options := fmt.Sprintf("mode=0700,uid=%d,gid=%d,size=%d,nr_inodes=65536", s.UID, s.UID, s.Spec.Limits.Disk)
		if err := (mount{"tmpfs", full, "tmpfs", noExtras, options}).do(); err != nil {
			return err
		}
		for _, f := range s.Spec.Files {
			if !inside(f.Path, name) {
				continue
			}
			if err := writeFile(root, f, s.UID); err != nil {
				return err
			}
		}
		// Directories made for those files belong to the process too.
		err = filepath.WalkDir(full, func(p string, d fs.DirEntry, err error) error {
			if err != nil || !d.IsDir() {
				return err
			}
			return os.Chown(p, s.UID, s.UID)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// command resolves what to run and its environment, from inside the new
// root.
func (s *setup) command() (argv0 string, env []string, err error) {
	vars := map[string]string{"PATH": "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "HOME": "/"}
	if len(s.Spec.Write) > 0 {
		vars["HOME"] = s.Spec.Write[0]
	}
	for _, kv := range s.Env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			vars[k] = v
		}
	}
	for k, v := range s.Spec.Env {
		vars[k] = v
	}
	for k, v := range vars {
		env = append(env, k+"="+v)
	}
	slices.Sort(env)
	dir := s.Spec.Dir
	if dir == "" {
		dir = s.Dir
	}
	if dir != "" {
		if err := os.Chdir(dir); err != nil {
			return "", nil, fmt.Errorf("working directory: %w", err)
		}
	}
	os.Setenv("PATH", vars["PATH"])
	argv0, err = exec.LookPath(s.Spec.Command[0])
	if err != nil {
		return "", nil, fmt.Errorf("command not found in the sandbox: %w", err)
	}
	return argv0, env, nil
}

// lockDown gives up every privilege of this process and its children.
func lockDown(uid, gid int, groups []int, dieWithParent bool) error {
	unix.Umask(0o022)
	if err := syscall.Setrlimit(unix.RLIMIT_CORE, &syscall.Rlimit{}); err != nil {
		return err
	}
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &syscall.Rlimit{Cur: 1024, Max: 4096}); err != nil {
		return err
	}
	if err := unix.CloseRange(3, ^uint(0), unix.CLOSE_RANGE_CLOEXEC); err != nil {
		return fmt.Errorf("close_range: %w", err)
	}
	capabilities := func(err error) error { return protectionError(backend.Capabilities, err) }
	for c := uintptr(0); c <= 63; c++ {
		err := unix.Prctl(unix.PR_CAPBSET_DROP, c, 0, 0, 0)
		if errors.Is(err, unix.EINVAL) {
			break // past the last capability of this kernel
		}
		if err != nil {
			return capabilities(err)
		}
	}
	if err := unix.Prctl(unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_CLEAR_ALL, 0, 0, 0); err != nil {
		return capabilities(err)
	}
	if err := errors.Join(
		syscall.Setgroups(groups),
		syscall.Setresgid(gid, gid, gid),
		syscall.Setresuid(uid, uid, uid),
	); err != nil {
		return protectionError(backend.User, err)
	}
	// Changing the user cleared the signal set when this process started.
	if dieWithParent {
		if err := unix.Prctl(unix.PR_SET_PDEATHSIG, uintptr(unix.SIGKILL), 0, 0, 0); err != nil {
			return protectionError(backend.Cleanup, err)
		}
	}
	return installFilter()
}
