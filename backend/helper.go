package backend

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/TrunchbullCI/sandspec/internal/wire"
)

const (
	openTimeout = 30 * time.Second
	// maxUnread is how much output a process may write before anyone reads
	// it. More than this is a flood, and the process is stopped.
	maxUnread      = 8 << 20
	maxDiagnostics = 64 << 10
)

// DefaultInstance is the Lima instance used on a Mac.
const DefaultInstance = "simbox"

// Helper is the backend that uses this repository's simbox helper.
type Helper struct {
	// Path is the helper binary on the Linux machine. It defaults to the
	// SIMBOX environment variable, then to "simbox" in PATH.
	Path string
	// Instance is the Lima instance used on a Mac. It defaults to the
	// SIMBOX_INSTANCE environment variable, then to [DefaultInstance].
	Instance string
}

// Command returns the command line that runs a helper subcommand on the Linux
// machine, through Lima and sudo where needed.
func (h Helper) Command(args ...string) ([]string, error) {
	path := cmp.Or(h.Path, os.Getenv("SIMBOX"), "simbox")
	switch runtime.GOOS {
	case "linux":
		full, err := exec.LookPath(path)
		if err != nil {
			return nil, fmt.Errorf("the simbox helper is not installed: %w; build it with \"go build ./cmd/simbox\"", err)
		}
		if os.Geteuid() != 0 {
			return append([]string{"sudo", "-n", full}, args...), nil
		}
		return append([]string{full}, args...), nil
	case "darwin":
		if _, err := exec.LookPath("limactl"); err != nil {
			return nil, errors.New("sandboxes need Linux; install Lima with \"brew install lima\", then run \"make lima\"")
		}
		instance := cmp.Or(h.Instance, os.Getenv("SIMBOX_INSTANCE"), DefaultInstance)
		return append([]string{"limactl", "shell", "--workdir", "/", instance, "sudo", "-n", path}, args...), nil
	}
	return nil, fmt.Errorf("sandboxes are not supported on %s", runtime.GOOS)
}

// Open starts the helper.
func (h Helper) Open(ctx context.Context) (Session, error) {
	argv, err := h.Command("serve")
	if err != nil {
		return nil, err
	}
	// Not CommandContext: closing the session is what ends the helper, so it
	// always gets to clean up.
	cmd := exec.Command(argv[0], argv[1:]...)
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	s := &helperSession{cmd: cmd, in: in, enc: json.NewEncoder(in), procs: map[int]*helperProcess{}, lost: make(chan struct{})}
	cmd.Stderr = &s.stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start the simbox helper: %w", err)
	}
	hello := make(chan error, 1)
	go s.read(out, hello)
	select {
	case err = <-hello:
	case <-ctx.Done():
		err = ctx.Err()
	case <-time.After(openTimeout):
		err = errors.New("no answer")
	}
	if err != nil {
		s.Close()
		return nil, fmt.Errorf("start the simbox helper: %w%s; run \"simbox doctor\" to find out why", err, s.stderr.suffix())
	}
	return s, nil
}

type helperSession struct {
	cmd    *exec.Cmd
	stderr tail

	writeMu sync.Mutex
	in      io.WriteCloser
	enc     *json.Encoder

	mu     sync.Mutex
	nextID int
	procs  map[int]*helperProcess

	lost      chan struct{} // closed when the helper is gone
	closeOnce sync.Once
	closeErr  error
}

func (s *helperSession) send(r wire.Request) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.enc.Encode(r); err != nil {
		return fmt.Errorf("the simbox helper is gone: %w", err)
	}
	return nil
}

func (s *helperSession) read(out io.Reader, hello chan<- error) {
	dec := json.NewDecoder(out)
	var first wire.Event
	err := dec.Decode(&first)
	switch {
	case err != nil:
		hello <- errors.New("it exited before answering")
	case first.Type != wire.Hello:
		hello <- errors.New(cmp.Or(first.Error, "it sent an unexpected answer"))
	case first.Version != wire.Version:
		err = fmt.Errorf("it speaks protocol %d, this library needs %d; rebuild it", first.Version, wire.Version)
		hello <- err
	default:
		hello <- nil
	}
	for err == nil {
		var e wire.Event
		if err = dec.Decode(&e); err == nil {
			s.mu.Lock()
			p := s.procs[e.ID]
			s.mu.Unlock()
			if p != nil {
				p.handle(e)
			}
		}
	}
	io.Copy(io.Discard, out)
	close(s.lost)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.procs {
		p.finish(Exit{Code: -1, Reason: "the simbox helper stopped", Lost: true})
	}
}

func (s *helperSession) Start(ctx context.Context, spec Spec) (Process, error) {
	data, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	p := &helperProcess{
		session: s, started: make(chan wire.Event, 1), stopped: make(chan wire.Event, 1),
		done: make(chan struct{}),
	}
	p.output.cond.L = &p.output.mu
	s.mu.Lock()
	s.nextID++
	p.id = s.nextID
	s.procs[p.id] = p
	s.mu.Unlock()
	if err := s.send(wire.Request{ID: p.id, Op: wire.Start, Spec: data}); err != nil {
		return nil, err
	}
	select {
	case e := <-p.started:
		if e.Type == wire.Failed {
			if e.Protection != "" {
				return nil, &UnavailableError{Protection: e.Protection, Reason: e.Error}
			}
			return nil, errors.New(e.Error)
		}
		p.image = e.Image
		if err := json.Unmarshal(e.Enforced, &p.enforced); err != nil {
			return nil, fmt.Errorf("helper report: %w", err)
		}
		return p, nil
	case <-s.lost:
		return nil, fmt.Errorf("the simbox helper stopped%s", s.stderr.suffix())
	case <-ctx.Done():
		// The start may still succeed; make sure nothing outlives it.
		_ = s.send(wire.Request{ID: p.id, Op: wire.Stop})
		return nil, ctx.Err()
	}
}

// Close ends the helper, which first stops every process it started.
func (s *helperSession) Close() error {
	s.closeOnce.Do(func() {
		s.writeMu.Lock()
		s.in.Close()
		s.writeMu.Unlock()
		done := make(chan error, 1)
		go func() {
			<-s.lost
			done <- s.cmd.Wait()
		}()
		select {
		case err := <-done:
			if err != nil {
				s.closeErr = fmt.Errorf("simbox helper: %w%s", err, s.stderr.suffix())
			}
		case <-time.After(openTimeout):
			s.cmd.Process.Kill()
			s.closeErr = errors.New("the simbox helper did not exit")
		}
	})
	return s.closeErr
}

type helperProcess struct {
	session  *helperSession
	id       int
	image    string
	enforced []Protection

	started, stopped chan wire.Event

	output output
	stderr tail

	once sync.Once
	done chan struct{}
	exit Exit
}

func (p *helperProcess) handle(e wire.Event) {
	switch e.Type {
	case wire.Started, wire.Failed:
		p.started <- e
	case wire.Output:
		if !p.output.add(e.Data) {
			p.finish(Exit{Code: -1, Reason: "wrote over 8 MiB that nobody read"})
			go p.session.send(wire.Request{ID: p.id, Op: wire.Stop})
		}
	case wire.Errors:
		p.stderr.Write(e.Data)
	case wire.Exited:
		var exit Exit
		if err := json.Unmarshal(e.Exit, &exit); err != nil {
			exit = Exit{Code: -1, Reason: "the helper sent an invalid exit report", Lost: true}
		}
		p.finish(exit)
	case wire.Stopped:
		select {
		case p.stopped <- e:
		default:
		}
	}
}

func (p *helperProcess) finish(e Exit) {
	p.once.Do(func() {
		p.exit = e
		close(p.done)
		p.output.end()
	})
}

func (p *helperProcess) Write(data []byte) (int, error) {
	select {
	case <-p.done:
		return 0, errors.New("the process has exited")
	default:
	}
	if err := p.session.send(wire.Request{ID: p.id, Op: wire.Input, Data: data}); err != nil {
		return 0, err
	}
	return len(data), nil
}

func (p *helperProcess) CloseInput() error {
	return p.session.send(wire.Request{ID: p.id, Op: wire.CloseInput})
}

func (p *helperProcess) Output() io.Reader      { return &p.output }
func (p *helperProcess) Diagnostics() string    { return p.stderr.String() }
func (p *helperProcess) Enforced() []Protection { return p.enforced }
func (p *helperProcess) Image() string          { return p.image }
func (p *helperProcess) Done() <-chan struct{}  { return p.done }
func (p *helperProcess) Exit() Exit             { return p.exit }

func (p *helperProcess) Stop(ctx context.Context) error {
	if err := p.session.send(wire.Request{ID: p.id, Op: wire.Stop}); err != nil {
		return err
	}
	select {
	case e := <-p.stopped:
		p.finish(Exit{Signal: "SIGKILL"})
		if e.Error != "" {
			return errors.New(e.Error)
		}
		return nil
	case <-p.session.lost:
		return errors.New("the simbox helper stopped before confirming the cleanup")
	case <-ctx.Done():
		return ctx.Err()
	}
}

// output buffers standard output until it is read.
type output struct {
	mu    sync.Mutex
	cond  sync.Cond
	buf   []byte
	ended bool
}

func (o *output) add(data []byte) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.ended {
		return true
	}
	if len(o.buf)+len(data) > maxUnread {
		return false
	}
	o.buf = append(o.buf, data...)
	o.cond.Broadcast()
	return true
}

func (o *output) end() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.ended = true
	o.cond.Broadcast()
}

func (o *output) Read(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for len(o.buf) == 0 {
		if o.ended {
			return 0, io.EOF
		}
		o.cond.Wait()
	}
	n := copy(p, o.buf)
	o.buf = o.buf[n:]
	return n, nil
}

// tail keeps the end of what is written to it.
type tail struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - maxDiagnostics; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

func (t *tail) suffix() string {
	if s := strings.TrimSpace(t.String()); s != "" {
		return ": " + s
	}
	return ""
}
