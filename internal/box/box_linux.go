package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"

	"golang.org/x/sys/unix"

	"example.com/simulation-go/internal/wire"
	"example.com/simulation-go/sandbox"
)

const (
	// firstUID is far from the IDs that images and hosts use, so file
	// permissions never match by accident.
	firstUID = 900_000

	stageDir = "/run/simbox"
)

// box is one sandbox.
type box struct {
	id     int
	server *server
	spec   sandbox.Spec
	uid    int

	image    string
	enforced []sandbox.Protection
	cgroup   string
	cmd      *exec.Cmd
	control  *os.File
	netns    *os.File
	forwards []io.Closer

	input          *inputQueue
	stdout, stderr *os.File

	ctx    context.Context
	cancel context.CancelFunc
	// settled is closed when start has returned. Fields above are only
	// written before that.
	settled chan struct{}
	started bool
	exited  chan struct{}
	ending  atomic.Bool

	stopOnce sync.Once
	stopErr  error
}

func newBox(ctx context.Context, id int, s *server) *box {
	b := &box{
		id: id, server: s, uid: firstUID + os.Getpid()%10_000*100 + id%100,
		input: newInputQueue(), settled: make(chan struct{}), exited: make(chan struct{}),
	}
	b.ctx, b.cancel = context.WithCancel(ctx)
	return b
}

func (b *box) running() bool {
	select {
	case <-b.settled:
		return b.started && !b.ending.Load()
	default:
		return false
	}
}

// setup is what the init process needs to build the sandbox from inside.
type setup struct {
	Spec  sandbox.Spec
	Lower string
	UID   int
	Hosts []hostEntry
	Env   []string
	Dir   string
}

// start builds the sandbox, confirms every protection, and only then lets the
// command run.
func (b *box) start(spec json.RawMessage) error {
	defer close(b.settled)
	err := json.Unmarshal(spec, &b.spec)
	if err != nil {
		return err
	}
	s := setup{UID: b.uid, Spec: b.spec}
	if s.Lower, s.Env, s.Dir, err = b.root(); err != nil {
		return err
	}
	if s.Hosts, err = hostEntries(b.spec.Connect); err != nil {
		return err
	}
	if b.cgroup, err = b.server.group.create(b.id, b.spec.Limits); err != nil {
		return protectionError(sandbox.Memory, fmt.Errorf("create cgroup: %w", err))
	}
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		return err
	}
	if err := b.fork(); err != nil {
		return err
	}
	if err := json.NewEncoder(b.control).Encode(s); err != nil {
		return fmt.Errorf("configure sandbox: %w", err)
	}
	if err := b.await("mounted"); err != nil {
		return err
	}
	if b.netns, err = os.Open(fmt.Sprintf("/proc/%d/ns/net", b.cmd.Process.Pid)); err != nil {
		return protectionError(sandbox.Network, err)
	}
	for _, h := range s.Hosts {
		l, err := b.forward(h)
		if err != nil {
			return protectionError(sandbox.Network, fmt.Errorf("forward to %s: %w", h.Endpoint.Host, err))
		}
		b.forwards = append(b.forwards, l)
	}
	if err := b.next(); err != nil {
		return err
	}
	if err := b.await("ready"); err != nil {
		return err
	}
	if b.enforced, err = b.verify(); err != nil {
		return err
	}
	if err := b.next(); err != nil {
		return err
	}
	// The control socket closes when the command replaces init.
	if err := b.await(""); err != nil {
		return err
	}
	if err := b.ctx.Err(); err != nil {
		return err
	}
	b.started = true
	return nil
}

func (b *box) root() (dir string, env []string, workdir string, err error) {
	if b.spec.RootFS != "" {
		if info, err := os.Stat(b.spec.RootFS); err != nil || !info.IsDir() {
			return "", nil, "", fmt.Errorf("root filesystem %q is not a directory on this machine", b.spec.RootFS)
		}
		dir, err := filepath.Abs(b.spec.RootFS)
		b.image = "directory " + dir
		return dir, nil, "/", err
	}
	img, err := pull(b.ctx, imageCache, b.spec.Image)
	if err != nil {
		return "", nil, "", fmt.Errorf("image %q: %w", b.spec.Image, err)
	}
	b.image = img.name
	return img.dir, img.config.Env, img.config.WorkingDir, nil
}

// fork starts the init process directly in its cgroup and namespaces.
func (b *box) fork() error {
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	b.control = os.NewFile(uintptr(pair[0]), "control")
	child := os.NewFile(uintptr(pair[1]), "control")
	defer child.Close()
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return err
	}
	defer stdinR.Close()
	go b.input.copyTo(stdinW)
	var stdoutW, stderrW *os.File
	if b.stdout, stdoutW, err = os.Pipe(); err != nil {
		return err
	}
	defer stdoutW.Close()
	if b.stderr, stderrW, err = os.Pipe(); err != nil {
		return err
	}
	defer stderrW.Close()
	cgroup, err := os.Open(filepath.Join(cgroupMount, b.cgroup))
	if err != nil {
		return err
	}
	defer cgroup.Close()

	cmd := exec.Command("/proc/self/exe", "init")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdinR, stdoutW, stderrW
	cmd.ExtraFiles = []*os.File{child}
	cmd.Env = []string{}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: unix.CLONE_NEWNS | unix.CLONE_NEWPID | unix.CLONE_NEWNET |
			unix.CLONE_NEWIPC | unix.CLONE_NEWUTS | unix.CLONE_NEWCGROUP,
		UseCgroupFD: true,
		CgroupFD:    int(cgroup.Fd()),
		Pdeathsig:   unix.SIGKILL,
		Setsid:      true,
	}
	if err := b.server.forker.do(cmd.Start); err != nil {
		return protectionError(sandbox.Processes, fmt.Errorf("create namespaces: %w", err))
	}
	b.cmd = cmd
	return nil
}

// stage is a message from init. An empty Name with no error means init was
// replaced by the command.
type stage struct {
	Name       string
	Error      string
	Protection string
}

func (b *box) await(want string) error {
	var got stage
	err := json.NewDecoder(io.LimitReader(oneLine{b.control}, 64<<10)).Decode(&got)
	switch {
	case errors.Is(err, io.EOF) && want == "":
		return nil
	case err != nil:
		text, _ := io.ReadAll(io.LimitReader(b.stderr, 4096))
		return fmt.Errorf("the sandbox failed while starting (%s): %v %s", want, err, text)
	case got.Protection != "":
		return protectionError(got.Protection, errors.New(got.Error))
	case got.Error != "":
		return errors.New(got.Error)
	case got.Name != want:
		return fmt.Errorf("sandbox reported %q, want %q", got.Name, want)
	}
	return nil
}

func (b *box) next() error {
	_, err := b.control.Write([]byte{'\n'})
	return err
}

// oneLine reads a byte at a time, so a decoder takes nothing that is meant
// for a later one.
type oneLine struct{ r io.Reader }

func (o oneLine) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return o.r.Read(p[:1])
}

// run relays output until the command exits.
func (b *box) run() {
	b.control.Close()
	var wg sync.WaitGroup
	relay := func(kind string, r io.Reader) {
		buf := make([]byte, 32<<10)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				b.server.send(wire.Event{ID: b.id, Type: kind, Data: buf[:n]})
			}
			if err != nil {
				return
			}
		}
	}
	wg.Go(func() { relay(wire.Output, b.stdout) })
	wg.Go(func() { relay(wire.Errors, b.stderr) })
	wg.Wait()
	_ = b.cmd.Wait() // the exit is read from ProcessState
	exit := sandbox.Exit{Code: b.cmd.ProcessState.ExitCode(), OutOfMemory: outOfMemory(b.cgroup)}
	if status, ok := b.cmd.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		exit.Signal = unix.SignalName(status.Signal())
	}
	data, _ := json.Marshal(exit)
	b.server.send(wire.Event{ID: b.id, Type: wire.Exited, Exit: data})
	close(b.exited)
}

// stop kills the sandbox and confirms that nothing of it is left.
func (b *box) stop() error {
	b.stopOnce.Do(func() {
		b.ending.Store(true)
		b.cancel()
		<-b.settled
		for _, f := range b.forwards {
			f.Close()
		}
		if b.started {
			// run reports the exit before the cgroup and its counters go.
			_ = os.WriteFile(filepath.Join(cgroupMount, b.cgroup, "cgroup.kill"), []byte("1"), 0)
			<-b.exited
		}
		if b.cgroup != "" {
			if err := removeCgroup(b.cgroup); err != nil {
				b.stopErr = fmt.Errorf("sandbox %q: %w", b.spec.Name, err)
			}
		}
		if b.cmd != nil && !b.started {
			_ = b.cmd.Wait() // killed above
		}
		b.input.close()
		for _, f := range []*os.File{b.control, b.netns, b.stdout, b.stderr} {
			if f != nil {
				f.Close()
			}
		}
	})
	return b.stopErr
}

const maxInput = 8 << 20

// inputQueue lets the session continue when a command does not read its
// input.
type inputQueue struct {
	mu     sync.Mutex
	cond   sync.Cond
	buf    []byte
	closed bool
}

func newInputQueue() *inputQueue {
	q := &inputQueue{}
	q.cond.L = &q.mu
	return q
}

// add drops input beyond maxInput. A command that far behind has missed its
// turns anyway.
func (q *inputQueue) add(data []byte) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.closed && len(q.buf)+len(data) <= maxInput {
		q.buf = append(q.buf, data...)
		q.cond.Signal()
	}
}

func (q *inputQueue) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	q.cond.Signal()
}

func (q *inputQueue) copyTo(w *os.File) {
	defer w.Close()
	for {
		q.mu.Lock()
		for len(q.buf) == 0 && !q.closed {
			q.cond.Wait()
		}
		data := q.buf
		q.buf = nil
		q.mu.Unlock()
		if len(data) == 0 {
			return
		}
		if _, err := w.Write(data); err != nil {
			q.close()
			return
		}
	}
}
