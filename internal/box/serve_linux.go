// Package box is the Linux side of the sandbox: it runs inside the simbox
// helper, as root, and uses kernel primitives directly.
package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/TrunchbullCI/sandspec/backend"
	"github.com/TrunchbullCI/sandspec/internal/wire"
)

// protectionError names the protection that could not be put in place.
func protectionError(name string, err error) error {
	return &backend.UnavailableError{Protection: name, Reason: err.Error()}
}

type server struct {
	group  *group
	forker *forker

	outMu sync.Mutex
	enc   *json.Encoder

	mu    sync.Mutex
	boxes map[int]*box
}

// Serve answers one library session until in ends, then removes everything it
// started.
func Serve(in io.Reader, out io.Writer) error {
	s := &server{enc: json.NewEncoder(out), boxes: map[int]*box{}, forker: newForker()}
	hello := wire.Event{Type: wire.Hello, Version: wire.Version}
	err := s.open()
	if err != nil {
		hello.Type, hello.Error = wire.Failed, err.Error()
	}
	s.send(hello)
	if err != nil {
		return err
	}
	defer s.group.remove()

	// If the library dies, writing to it must fail instead of ending the
	// helper before it has cleaned up.
	signal.Notify(make(chan os.Signal, 1), unix.SIGPIPE)
	ctx, cancel := signal.NotifyContext(context.Background(), unix.SIGINT, unix.SIGTERM, unix.SIGHUP)
	defer cancel()
	requests := make(chan wire.Request)
	go func() {
		defer close(requests)
		dec := json.NewDecoder(in)
		for {
			var r wire.Request
			if dec.Decode(&r) != nil {
				return
			}
			requests <- r
		}
	}()
	defer s.stopAll()
	for {
		select {
		case <-ctx.Done():
			return nil
		case r, ok := <-requests:
			if !ok {
				return nil
			}
			s.handle(ctx, r)
		}
	}
}

func (s *server) open() (err error) {
	if os.Geteuid() != 0 {
		return errors.New("the helper must run as root")
	}
	s.group, err = newGroup()
	return err
}

func (s *server) send(e wire.Event) {
	s.outMu.Lock()
	defer s.outMu.Unlock()
	// A broken pipe also ends the input, which is where it is handled.
	_ = s.enc.Encode(e)
}

func (s *server) handle(ctx context.Context, r wire.Request) {
	s.mu.Lock()
	b := s.boxes[r.ID]
	if b == nil && r.Op == wire.Start {
		b = newBox(ctx, r.ID, s)
		s.boxes[r.ID] = b
	}
	s.mu.Unlock()
	if b == nil {
		return
	}
	switch r.Op {
	case wire.Start:
		go s.start(b, r.Spec)
	case wire.Input:
		b.input.add(r.Data)
	case wire.CloseInput:
		b.input.close()
	case wire.Stop:
		go func() {
			e := wire.Event{ID: r.ID, Type: wire.Stopped}
			if err := b.stop(); err != nil {
				e.Error = err.Error()
			}
			s.send(e)
		}()
	}
}

func (s *server) start(b *box, data json.RawMessage) {
	if err := b.start(data); err != nil {
		e := wire.Event{ID: b.id, Type: wire.Failed, Error: err.Error()}
		var unavailable *backend.UnavailableError
		if errors.As(err, &unavailable) {
			e.Protection, e.Error = unavailable.Protection, unavailable.Reason
		}
		if stopErr := b.stop(); stopErr != nil {
			e.Error += "; " + stopErr.Error()
		}
		s.send(e)
		return
	}
	enforced, _ := json.Marshal(b.enforced)
	s.send(wire.Event{ID: b.id, Type: wire.Started, Enforced: enforced, Image: b.image})
	b.run()
}

func (s *server) stopAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	var wg sync.WaitGroup
	for _, b := range s.boxes {
		wg.Go(func() {
			if err := b.stop(); err != nil {
				fmt.Fprintln(os.Stderr, err)
			}
		})
	}
	wg.Wait()
}

// peer returns the running box with a name.
func (s *server) peer(name string) *box {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, b := range s.boxes {
		if b.running() && b.spec.Name == name {
			return b
		}
	}
	return nil
}

// forker starts processes from one thread that never exits. The kernel sends
// a child its parent-death signal when the thread that forked it exits, not
// the process.
type forker struct{ jobs chan func() }

func newForker() *forker {
	f := &forker{jobs: make(chan func())}
	go func() {
		runtime.LockOSThread()
		for job := range f.jobs {
			job()
		}
	}()
	return f
}

func (f *forker) do(job func() error) error {
	done := make(chan error)
	f.jobs <- func() { done <- job() }
	return <-done
}
