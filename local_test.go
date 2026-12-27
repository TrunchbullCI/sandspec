package sim

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TrunchbullCI/sandspec/backend"
)

// localBackend runs processes without any isolation. It exists only in tests,
// so the engine can be tested on any machine. Commands re-run this test
// binary; see TestMain.
type localBackend struct {
	claims func() []backend.Protection

	mu      sync.Mutex
	started []string
	stopped []string
}

func newLocalBackend() *localBackend {
	return &localBackend{claims: func() []backend.Protection {
		var all []backend.Protection
		for _, name := range backend.Required() {
			all = append(all, backend.Protection{Name: name, Detail: "claimed by a test"})
		}
		return all
	}}
}

func (b *localBackend) Open(context.Context) (backend.Session, error) { return b, nil }
func (b *localBackend) Close() error                                  { return nil }

func (b *localBackend) Start(_ context.Context, spec backend.Spec) (backend.Process, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(self)
	cmd.Env = []string{"SIM_TEST_ROLE=" + spec.Command[0]}
	p := &localProcess{cmd: cmd, claims: b.claims(), done: make(chan struct{})}
	p.stop = func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.stopped = append(b.stopped, spec.Name)
	}
	if p.in, err = cmd.StdinPipe(); err != nil {
		return nil, err
	}
	r, w := io.Pipe()
	p.out = r
	cmd.Stdout, cmd.Stderr = w, &p.stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	b.mu.Lock()
	b.started = append(b.started, spec.Name)
	b.mu.Unlock()
	go func() {
		_ = cmd.Wait()
		p.exit.Code = cmd.ProcessState.ExitCode()
		close(p.done)
		w.Close()
	}()
	return p, nil
}

type localProcess struct {
	cmd    *exec.Cmd
	in     io.WriteCloser
	out    *io.PipeReader
	stderr bytes.Buffer
	claims []backend.Protection
	exit   backend.Exit
	done   chan struct{}
	stop   func()
}

func (p *localProcess) Write(b []byte) (int, error)    { return p.in.Write(b) }
func (p *localProcess) CloseInput() error              { return p.in.Close() }
func (p *localProcess) Output() io.Reader              { return p.out }
func (p *localProcess) Enforced() []backend.Protection { return p.claims }
func (p *localProcess) Image() string                  { return "none" }
func (p *localProcess) Done() <-chan struct{}          { return p.done }
func (p *localProcess) Exit() backend.Exit             { return p.exit }
func (p *localProcess) Diagnostics() string {
	<-p.done
	return p.stderr.String()
}

func (p *localProcess) Stop(context.Context) error {
	_ = p.cmd.Process.Kill()
	p.out.Close()
	<-p.done
	p.stop()
	return nil
}

// TestMain lets the test binary play the roles of the processes it starts.
func TestMain(m *testing.M) {
	role := os.Getenv("SIM_TEST_ROLE")
	if role == "" {
		os.Exit(m.Run())
	}
	switch role {
	case "world":
		if err := ServeWorld(newRace(), os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case "grader":
		var r Record
		if err := json.NewDecoder(os.Stdin).Decode(&r); err != nil {
			os.Exit(1)
		}
		json.NewEncoder(os.Stdout).Encode(Grade{Pass: r.End == EndDone, Score: float64(r.Steps)})
	case "crash":
		fmt.Fprintln(os.Stderr, "boom")
		os.Exit(3)
	default:
		playRole(role)
	}
	os.Exit(0)
}

func playRole(role string) {
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		var m struct {
			Type     string
			Turn     int
			Rejected string
		}
		if err := json.Unmarshal(in.Bytes(), &m); err != nil {
			os.Exit(1)
		}
		if m.Type != "observe" {
			continue
		}
		switch role {
		case "walker":
			fmt.Printf("{\"turn\":%d,\"action\":{\"by\":1}}\n", m.Turn)
		case "chatty": // says something else first, then corrects itself
			if m.Rejected == "" {
				fmt.Println("let me think...")
			} else {
				fmt.Printf("{\"turn\":%d,\"action\":{\"by\":1}}\n", m.Turn)
			}
		case "late": // answers the first turn only after its deadline
			if m.Turn == 1 {
				time.Sleep(400 * time.Millisecond)
				fmt.Println(`{"turn":1,"action":{"by":3}}`)
			} else {
				fmt.Printf("{\"turn\":%d,\"action\":{\"by\":1}}\n", m.Turn)
			}
		}
	}
}

// race is the world the tests use: players move along a line, and the first
// at the goal wins. Moves of 1 to 3 are valid; so is any seed.
type race struct {
	players []string
	pos     map[string]int
	goal    int
	steps   int
	turns   bool // one player at a time
}

type move struct {
	By int `json:"by"`
}

type track struct {
	Step int            `json:"step"`
	Me   int            `json:"me"`
	All  map[string]int `json:"all"`
}

type podium struct {
	Winners []string       `json:"winners"`
	Goal    int            `json:"goal"`
	Pos     map[string]int `json:"pos"`
}

func newRace() World[move, track] { return &race{} }
func newDuel() World[move, track] { return &race{turns: true} }

func (r *race) Reset(s Setup) (Status, error) {
	*r = race{players: s.Players, pos: map[string]int{}, goal: 5 + s.Rand().IntN(20), turns: r.turns}
	for _, p := range s.Players {
		r.pos[p] = 0
	}
	return r.status(), nil
}

func (r *race) status() Status {
	s := Status{Due: r.players}
	if r.turns {
		s.Due = []string{r.players[r.steps%len(r.players)]}
	}
	var winners []string
	for p, x := range r.pos {
		if x >= r.goal {
			winners = append(winners, p)
		}
	}
	slices.Sort(winners)
	s.Done = len(winners) > 0
	s.Outcome = podium{winners, r.goal, r.pos}
	return s
}

func (r *race) Observe(p string) (track, error) { return track{r.steps, r.pos[p], r.pos}, nil }

func (r *race) Check(p string, m move) error {
	if m.By < 1 || m.By > 3 {
		return fmt.Errorf("by must be 1 to 3, not %d", m.By)
	}
	return nil
}

func (r *race) Step(s Step[move]) (Status, error) {
	r.steps++
	for p, m := range s.Actions {
		r.pos[p] += m.By
	}
	return r.status(), nil
}

// always moves by a fixed amount.
func always(by int) Agent {
	return Script(func() func(track) (move, error) {
		return func(track) (move, error) { return move{by}, nil }
	})
}

func racers(agents ...Agent) []Participant {
	var ps []Participant
	for i, a := range agents {
		ps = append(ps, Participant{Name: string(rune('a' + i)), Agent: a})
	}
	return ps
}

func mustRun[A, O any](t *testing.T, s Simulation[A, O], o Options) Attempt {
	t.Helper()
	r, err := s.Run(t.Context(), o)
	if err != nil {
		t.Fatal(err)
	}
	return r.Attempts[0]
}

func logText(t *testing.T, l *Log) string {
	t.Helper()
	var b strings.Builder
	if _, err := l.WriteTo(&b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func countEvents(l *Log, kind EventType) int {
	n := 0
	for _, e := range l.Events {
		if e.Type == kind {
			n++
		}
	}
	return n
}
