package box

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/TrunchbullCI/sandspec/backend"
	"github.com/TrunchbullCI/sandspec/internal/wire"
)

// entry tells Enter what to become. The process is already inside.
type entry struct {
	Exec wire.Exec
	Env  map[string]string
	// Self runs the helper's own function of this name instead of Exec.
	Self string
}

// command is one command running in a started sandbox.
type command struct {
	cmd      *exec.Cmd
	cgroup   *cgroup
	enforced []backend.Protection
	stdin    *os.File
	stdout   *os.File
	stderr   *os.File
	stopOnce sync.Once
	stopErr  error
	timedOut bool
	timer    *time.Timer
	mu       sync.Mutex
}

var insideNamespaces = []struct {
	name string
	flag int
}{{"net", unix.CLONE_NEWNET}, {"ipc", unix.CLONE_NEWIPC}, {"uts", unix.CLONE_NEWUTS}, {"pid", unix.CLONE_NEWPID}, {"mnt", unix.CLONE_NEWNS}}

// startInside starts cmd in the namespaces of a process. The thread that joins
// them is never used again.
func startInside(pid int, cmd *exec.Cmd) error {
	var files []*os.File
	defer func() {
		for _, f := range files {
			f.Close()
		}
	}()
	for _, ns := range insideNamespaces {
		f, err := os.Open(fmt.Sprintf("/proc/%d/ns/%s", pid, ns.name))
		if err != nil {
			return errors.New("the sandbox is not running")
		}
		files = append(files, f)
	}
	result := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		result <- func() error {
			if err := unix.Unshare(unix.CLONE_FS); err != nil {
				return err
			}
			for i, ns := range insideNamespaces {
				if err := unix.Setns(int(files[i].Fd()), ns.flag); err != nil {
					return fmt.Errorf("join the %s namespace: %w", ns.name, err)
				}
			}
			if err := unix.Chdir("/"); err != nil {
				return err
			}
			return cmd.Start()
		}()
	}()
	return <-result
}

// enter starts a command in the sandbox. Anyone but root is locked down, and
// the kernel's view of that is read back before the command runs.
func (s *system) enter(e entry) (*command, error) {
	s.runs++
	c := &command{}
	var err error
	if c.cgroup, err = s.cgroup.child("run-" + strconv.Itoa(s.runs)); err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			c.stop()
		}
	}()
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	control, far := os.NewFile(uintptr(pair[0]), "control"), os.NewFile(uintptr(pair[1]), "control")
	defer control.Close()
	defer far.Close()
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer inR.Close()
	c.stdin = inW
	outR, outW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer outW.Close()
	c.stdout = outR
	errR, errW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer errW.Close()
	c.stderr = errR
	dir, err := os.Open(c.cgroup.file(""))
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	c.cmd = exec.Command("/proc/self/exe", "enter")
	c.cmd.Stdin, c.cmd.Stdout, c.cmd.Stderr = inR, outW, errW
	c.cmd.ExtraFiles = []*os.File{far}
	c.cmd.Env = []string{}
	c.cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(dir.Fd()), Setsid: true}
	if err := startInside(s.cmd.Process.Pid, c.cmd); err != nil {
		c.cmd = nil
		return nil, err
	}
	far.Close()
	if err := c.cgroup.add(c.cmd.Process.Pid); err != nil {
		return nil, err
	}
	if err := json.NewEncoder(control).Encode(e); err != nil {
		return nil, err
	}
	var got stage
	if err := json.NewDecoder(io.LimitReader(oneLine{control}, 64<<10)).Decode(&got); err != nil {
		return nil, fmt.Errorf("the command failed while starting: %w", err)
	}
	if got.Protection != "" {
		return nil, protectionError(got.Protection, errors.New(got.Error))
	}
	if got.Error != "" {
		return nil, errors.New(got.Error)
	}
	if e.Self == "" && e.Exec.User != "" && e.Exec.User != "root" {
		if c.enforced, err = s.verifyAgent(c, got.Name); err != nil {
			return nil, err
		}
	}
	if _, err := control.Write([]byte{'\n'}); err != nil {
		return nil, err
	}
	// The socket closes when the command takes over, or carries its error.
	got = stage{}
	if err := json.NewDecoder(io.LimitReader(control, 64<<10)).Decode(&got); err == nil && got.Error != "" {
		return nil, errors.New(got.Error)
	}
	if e.Exec.Timeout > 0 {
		c.mu.Lock()
		c.timer = time.AfterFunc(e.Exec.Timeout, func() {
			c.mu.Lock()
			c.timedOut = true
			c.mu.Unlock()
			_ = c.cgroup.kill()
		})
		c.mu.Unlock()
	}
	ok = true
	return c, nil
}

// verifyAgent confirms that the process waiting to become the command is an
// ordinary user without a way up. who is "uid gid group group...".
func (s *system) verifyAgent(c *command, who string) ([]backend.Protection, error) {
	status, err := readStatus(fmt.Sprintf("/proc/%d/status", c.cmd.Process.Pid))
	if err != nil {
		return nil, err
	}
	ids := strings.Fields(who)
	if len(ids) < 2 || ids[0] == "0" || slices.Contains(ids[1:], "0") {
		return nil, protectionError(backend.User, fmt.Errorf("the user has ids %q", who))
	}
	four := func(id string) string { return strings.Join(slices.Repeat([]string{id}, 4), "\t") }
	if status["Uid"] != four(ids[0]) || status["Gid"] != four(ids[1]) || slices.Contains(strings.Fields(status["Groups"]), "0") {
		return nil, protectionError(backend.User, fmt.Errorf("uid %q gid %q groups %q", status["Uid"], status["Gid"], status["Groups"]))
	}
	for _, set := range []string{"CapInh", "CapPrm", "CapEff", "CapBnd", "CapAmb"} {
		if strings.Trim(status[set], "0") != "" || status[set] == "" {
			return nil, protectionError(backend.Capabilities, fmt.Errorf("%s is %q", set, status[set]))
		}
	}
	if err := expect("NoNewPrivs", status["NoNewPrivs"], "1"); err != nil {
		return nil, protectionError(backend.NoNewPrivs, err)
	}
	if err := expect("Seccomp", status["Seccomp"], "2"); err != nil {
		return nil, protectionError(backend.Syscalls, err)
	}
	if _, err := os.Stat(c.cgroup.file("cgroup.kill")); err != nil {
		return nil, protectionError(backend.Cleanup, err)
	}
	return []backend.Protection{
		{Name: backend.User, Detail: "ordinary user " + ids[0]},
		{Name: backend.Capabilities, Detail: "none, and none can be gained"},
		{Name: backend.NoNewPrivs, Detail: "set, so sudo and other setuid programs give nothing"},
		{Name: backend.Syscalls, Detail: "seccomp allowlist"},
		{Name: backend.Cleanup, Detail: "everything it started is killed at the end"},
	}, nil
}

func (c *command) wait() backend.Exit {
	_ = c.cmd.Wait() // the exit is read from ProcessState
	exit := backend.Exit{Code: c.cmd.ProcessState.ExitCode(), OutOfMemory: c.cgroup.outOfMemory()}
	if status, ok := c.cmd.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		exit.Signal = unix.SignalName(status.Signal())
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.timer != nil {
		c.timer.Stop()
	}
	if c.timedOut {
		exit.Reason = "ran out of time"
	}
	return exit
}

// stop kills whatever is left of the command.
func (c *command) stop() error {
	c.stopOnce.Do(func() {
		c.stopErr = c.cgroup.remove()
		for _, f := range []*os.File{c.stdin, c.stdout, c.stderr} {
			if f != nil {
				f.Close()
			}
		}
		if c.cmd != nil && c.cmd.ProcessState == nil {
			go c.cmd.Wait() // reaps it if nobody else does
		}
	})
	return c.stopErr
}

// call runs one of the helper's own functions inside, as root.
func (s *system) call(name string, input, output any) error {
	c, err := s.enter(entry{Self: name, Exec: wire.Exec{Timeout: 2 * time.Minute}})
	if err != nil {
		return err
	}
	defer c.stop()
	go func() {
		_ = json.NewEncoder(c.stdin).Encode(input)
		c.stdin.Close()
	}()
	diagnostics := make(chan []byte, 1)
	go func() {
		text, _ := io.ReadAll(io.LimitReader(c.stderr, 64<<10))
		diagnostics <- text
	}()
	err = json.NewDecoder(c.stdout).Decode(output)
	if exit := c.wait(); err != nil {
		return fmt.Errorf("%s: %s: %s", name, exit, strings.TrimSpace(string(<-diagnostics)))
	}
	return nil
}

// Enter runs inside the sandbox, still as root and able to do anything. It
// becomes the requested user and then the requested command.
func Enter() {
	runtime.LockOSThread()
	control := os.NewFile(3, "control")
	enc := json.NewEncoder(control)
	fail := func(err error) {
		m := stage{Error: err.Error()}
		var unavailable *backend.UnavailableError
		if errors.As(err, &unavailable) {
			m.Protection, m.Error = unavailable.Protection, unavailable.Reason
		}
		_ = enc.Encode(m)
		os.Exit(1)
	}
	in := bufio.NewReader(control)
	line, err := in.ReadBytes('\n')
	if err != nil {
		os.Exit(1)
	}
	var e entry
	if err := json.Unmarshal(line, &e); err != nil {
		fail(err)
	}
	ready := func(who string) {
		_ = enc.Encode(stage{Name: who})
		if _, err := in.ReadByte(); err != nil {
			os.Exit(1)
		}
	}
	if e.Self != "" {
		os.Setenv("PATH", "/usr/sbin:/usr/bin:/sbin:/bin")
		ready(e.Self)
		control.Close()
		if err := insideFunctions[e.Self](os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	name := e.Exec.User
	if name == "" {
		name = "root"
	}
	who, err := lookUp(name)
	if err != nil {
		fail(err)
	}
	vars := map[string]string{
		"PATH": "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "LANG": "C.UTF-8",
		"HOME": who.home, "USER": name, "LOGNAME": name, "SHELL": "/bin/sh",
	}
	for _, more := range []map[string]string{e.Env, e.Exec.Env} {
		for k, v := range more {
			vars[k] = v
		}
	}
	var env []string
	for k, v := range vars {
		env = append(env, k+"="+v)
	}
	slices.Sort(env)
	if name != "root" {
		if err := lockDown(who.uid, who.gid, who.groups, false); err != nil {
			fail(err)
		}
	} else if err := unix.CloseRange(3, ^uint(0), unix.CLOSE_RANGE_CLOEXEC); err != nil {
		fail(err)
	}
	dir := e.Exec.Dir
	if dir == "" {
		dir = who.home
	}
	if err := os.Chdir(dir); err != nil {
		if e.Exec.Dir != "" {
			fail(err)
		}
		_ = os.Chdir("/")
	}
	ready(who.String())
	os.Setenv("PATH", vars["PATH"])
	argv0, err := exec.LookPath(e.Exec.Args[0])
	if err != nil {
		fail(err)
	}
	fail(fmt.Errorf("run %s: %w", argv0, syscall.Exec(argv0, e.Exec.Args, env)))
}

type account struct {
	uid, gid int
	groups   []int
	home     string
}

func (a account) String() string {
	return strings.Trim(fmt.Sprint(append([]int{a.uid, a.gid}, a.groups...)), "[]")
}

// lookUp reads the sandbox's own accounts.
func lookUp(name string) (account, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return account{}, fmt.Errorf("there is no user %q in the sandbox", name)
	}
	a := account{home: u.HomeDir}
	a.uid, _ = strconv.Atoi(u.Uid)
	a.gid, _ = strconv.Atoi(u.Gid)
	ids, err := u.GroupIds()
	if err != nil {
		return a, err
	}
	for _, id := range ids {
		n, err := strconv.Atoi(id)
		if err != nil {
			return a, err
		}
		if n != a.gid {
			a.groups = append(a.groups, n)
		}
	}
	return a, nil
}

func lookUpGroup(name string) (int, error) {
	g, err := user.LookupGroup(name)
	if err != nil {
		return 0, fmt.Errorf("there is no group %q in the sandbox", name)
	}
	return strconv.Atoi(g.Gid)
}
