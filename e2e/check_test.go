package e2e

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sim "github.com/TrunchbullCI/sandspec"
	"github.com/TrunchbullCI/sandspec/host"
	"github.com/TrunchbullCI/sandspec/sandbox"
)

// line is a machine at the end of a slow connection, which stands still until
// a time.
type line struct {
	host.VM
	delay time.Duration
	until atomic.Int64
}

func (h *line) stall(d time.Duration) { h.until.Store(time.Now().Add(d).UnixNano()) }

func (h *line) Connect(ctx context.Context) (io.ReadWriteCloser, error) {
	conn, err := h.VM.Connect(ctx)
	if err != nil {
		return nil, err
	}
	in, toUs := io.Pipe()
	fromUs, out := io.Pipe()
	go h.carry(toUs, conn)
	go h.carry(conn, fromUs)
	return &ends{in, out, conn}, nil
}

type ends struct {
	io.Reader
	io.Writer
	io.Closer
}

func (h *line) carry(to io.WriteCloser, from io.Reader) {
	type part struct {
		at   time.Time
		data []byte
	}
	parts := make(chan part, 1<<16)
	go func() {
		defer close(parts)
		for {
			buf := make([]byte, 32<<10)
			n, err := from.Read(buf)
			parts <- part{time.Now().Add(h.delay), buf[:n]}
			if err != nil {
				return
			}
		}
	}()
	defer to.Close()
	for p := range parts {
		time.Sleep(time.Until(p.at))
		time.Sleep(time.Until(time.Unix(0, h.until.Load())))
		if _, err := to.Write(p.data); err != nil {
			return
		}
	}
}

// watching is a scenario in which the shop is down from 4 to 6 seconds.
func watching(clock time.Duration, more ...sim.Happening) sim.Scenario {
	return sim.Scenario{
		Name: "watched", Sandbox: shop(sandbox.Network{Open: []int{8000}}),
		Mode:         sim.Dynamic{TickRate: 4, Duration: clock},
		Participants: []sim.Participant{{Name: "operator", User: "ops", Agent: script("true")}},
		Events: append([]sim.Happening{
			{Name: "gone", When: sim.Passing("site", 3*time.Second), Do: sim.StopService("shop")},
			{Name: "back", At: 6 * time.Second, Do: sim.Exec("systemctl start shop")},
		}, more...),
		Checks: []sim.Check{{Name: "site", Port: 8000, Path: sim.Always("/"), Limit: 250 * time.Millisecond}},
		Grader: func(_ context.Context, _ *sandbox.Live, r sim.Record) (sim.Grade, error) {
			return sim.Grade{Pass: true, Score: r.Uptime("site")}, nil
		},
	}
}

func TestChecksDoNotMeasureTheConnection(t *testing.T) {
	far := &line{VM: vm(t), delay: 300 * time.Millisecond}
	s := watching(14*time.Second, sim.Happening{Name: "stall", At: 9 * time.Second, Do: func(context.Context, *sandbox.Live) error {
		far.stall(8 * time.Second) // beyond the end of play
		return nil
	}})
	r, err := s.Run(t.Context(), far, sim.Options{}, sandbox.Options{})
	if err != nil {
		t.Fatal(err)
	}
	a := r.Attempts[0]
	t.Logf("uptime %.2f, %s", a.Grade.Score, a.Outcome)
	if a.Grade.Score < 0.75 || a.Grade.Score > 0.93 {
		t.Errorf("up %.2f of the time", a.Grade.Score)
	}
	for _, want := range []string{`"gone","back","stall"`, `"total":56`} {
		if !strings.Contains(string(a.Outcome), want) {
			t.Errorf("the outcome has no %s: %s", want, a.Outcome)
		}
	}
	if strings.Contains(string(a.Outcome), "left_out") {
		t.Errorf("answers are missing: %s", a.Outcome)
	}
}

// An answer that the server did not give in time counts, whoever made it slow.
func TestNoAnswerIsNotLeftOut(t *testing.T) {
	s := watching(8*time.Second, sim.Happening{Name: "asleep", Do: sim.Exec("systemctl kill --signal=STOP shop")})
	s.Events = s.Events[2:]
	r, err := s.Run(t.Context(), vm(t), sim.Options{}, sandbox.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if a := r.Attempts[0]; a.Grade.Score != 0 || !strings.Contains(string(a.Outcome), `"failure":"no answer within 250ms"`) || !strings.Contains(string(a.Outcome), `"total":32`) {
		t.Errorf("%+v, %s", *a.Grade, a.Outcome)
	}
}

// A server that sends headers without end gets no memory of the helper for it.
func TestHugeHeadersAreNoAnswer(t *testing.T) {
	const huge = `from http.server import *
class H(BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        for n in range(90): self.send_header("x%d" % n, "y" * 60000)
        self.end_headers()
ThreadingHTTPServer(("", 8000), H).serve_forever()
`
	l, err := shop(sandbox.Network{Open: []int{8000}}).Up(t.Context(), vm(t), sandbox.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if _, err := l.Shell(t.Context(), "cat > /srv/shop/app.py <<'END'\n"+huge+"END\nsystemctl restart shop"); err != nil {
		t.Fatal(err)
	}
	for range 50 {
		if _, err = l.Get(t.Context(), 8000, "/"); err != nil && !strings.Contains(err.Error(), "refused") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !errors.Is(err, sandbox.ErrNoAnswer) || !strings.Contains(err.Error(), "header") {
		t.Errorf("%v", err)
	}
}

func TestMissingAnswersBreakTheAttempt(t *testing.T) {
	far := &line{VM: vm(t)}
	s := watching(8*time.Second, sim.Happening{Name: "stall", At: 7 * time.Second, Do: func(context.Context, *sandbox.Live) error {
		far.stall(40 * time.Second)
		return nil
	}})
	r, err := s.Run(t.Context(), far, sim.Options{}, sandbox.Options{})
	if err == nil || !strings.Contains(err.Error(), "did not bring") {
		t.Fatal(err)
	}
	if a := r.Attempts[0]; a.Grade != nil || a.Err == nil {
		t.Errorf("it has a grade: %+v", a.Grade)
	}
}

func TestPageSaysHowLongTheServerTook(t *testing.T) {
	s := shop(sandbox.Network{Open: []int{8000}})
	l, err := s.Up(t.Context(), &line{VM: vm(t), delay: 200 * time.Millisecond}, sandbox.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	began := time.Now()
	page, err := l.Get(t.Context(), 8000, "/")
	if all := time.Since(began); err != nil || page.Took <= 0 || page.Took > 200*time.Millisecond || all < 400*time.Millisecond {
		t.Errorf("it took %s of %s, %v", page.Took, all, err)
	}
}
