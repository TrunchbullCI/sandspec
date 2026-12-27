package sim

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/TrunchbullCI/sandspec/backend"
)

func raceIn(mode Mode, agents ...Agent) Simulation[move, track] {
	return Simulation[move, track]{
		Name: "race", Mode: mode, World: InProcess(newRace), Participants: racers(agents...),
	}
}

func TestTurnsAlternate(t *testing.T) {
	s := raceIn(TurnBased{}, always(1), always(3))
	s.World = InProcess(newDuel)
	a := mustRun(t, s, Options{Seed: 1})
	if a.End != EndDone {
		t.Fatalf("end = %s", a.End)
	}
	var order []string
	for _, e := range a.Log.Events {
		if e.Type == EventStep {
			order = append(order, slices.Sorted(maps.Keys(e.Actions))...)
		}
	}
	for i, p := range order {
		if want := []string{"a", "b"}[i%2]; p != want {
			t.Fatalf("step %d was played by %s, want %s", i+1, p, want)
		}
	}
}

// Both players act on the same step, and neither observation shows the other's
// choice.
func TestSimultaneousTurns(t *testing.T) {
	a := mustRun(t, raceIn(TurnBased{}, always(1), always(3)), Options{})
	seen := map[int]int{}
	for _, e := range a.Log.Events {
		if e.Type == EventObserve {
			var o track
			if err := json.Unmarshal(e.Observation, &o); err != nil {
				t.Fatal(err)
			}
			if o.Step != e.Step || o.All["b"] != 3*e.Step {
				t.Fatalf("step %d: observation %s leaks or lags", e.Step, e.Observation)
			}
			seen[e.Step]++
		}
		if e.Type == EventStep && len(e.Actions) != 2 {
			t.Fatalf("step %d applied %d actions, want 2", e.Step, len(e.Actions))
		}
	}
	if seen[0] != 2 {
		t.Fatalf("%d players observed the start, want 2", seen[0])
	}
}

func TestInvalidActionDoesNotMoveTheWorld(t *testing.T) {
	stubborn := Script(func() func(track) (move, error) {
		calls := 0
		return func(track) (move, error) {
			calls++
			if calls%2 == 1 {
				return move{99}, nil
			}
			return move{1}, nil
		}
	})
	a := mustRun(t, raceIn(TurnBased{Retries: 1}, stubborn), Options{})
	st := a.Players["a"]
	if a.End != EndDone || st.Actions != a.Steps || st.Rejected != a.Steps {
		t.Fatalf("end %s after %d steps, stats %+v", a.End, a.Steps, st)
	}
	for i, e := range a.Log.Events {
		if e.Type == EventReject {
			next := a.Log.Events[i+1]
			if next.Type != EventObserve || next.Step != e.Step {
				t.Fatalf("after a rejection at step %d came %s at step %d", e.Step, next.Type, next.Step)
			}
			if e.Reason != "by must be 1 to 3, not 99" {
				t.Fatalf("reason = %q", e.Reason)
			}
		}
	}
}

func TestMissingPolicies(t *testing.T) {
	// Acts once, then only sends invalid actions.
	once := func() Agent {
		return Script(func() func(track) (move, error) {
			acted := false
			return func(track) (move, error) {
				if acted {
					return move{0}, nil
				}
				acted = true
				return move{2}, nil
			}
		})
	}
	t.Run("forfeit", func(t *testing.T) {
		a := mustRun(t, raceIn(TurnBased{}, once(), always(1)), Options{})
		if a.End != EndForfeit || !slices.Equal(a.Forfeits, []string{"a"}) || a.Steps != 1 {
			t.Fatalf("end %s, forfeits %v, steps %d", a.End, a.Forfeits, a.Steps)
		}
	})
	position := func(t *testing.T, m Missing) (int, int) {
		a := mustRun(t, raceIn(TurnBased{Missing: m, MaxSteps: 4}, once()), Options{Seed: 3})
		var p podium
		if err := json.Unmarshal(a.Outcome, &p); err != nil {
			t.Fatal(err)
		}
		return p.Pos["a"], a.Steps
	}
	t.Run("no-op", func(t *testing.T) {
		if pos, steps := position(t, NoOp); pos != 2 || steps != 4 {
			t.Fatalf("at %d after %d steps, want 2 after 4", pos, steps)
		}
	})
	t.Run("repeat last", func(t *testing.T) {
		if pos, steps := position(t, RepeatLast); pos != 2*steps {
			t.Fatalf("at %d after %d steps, want 2 per step", pos, steps)
		}
	})
}

func TestTurnTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hang := agentFunc(func(ctx context.Context, _ Turn) (json.RawMessage, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
		a := mustRun(t, raceIn(TurnBased{ActionTimeout: time.Hour}, hang), Options{})
		if a.End != EndForfeit || a.Players["a"].Missed != 1 || a.Duration != time.Hour {
			t.Fatalf("end %s after %s, stats %+v", a.End, a.Duration, a.Players["a"])
		}
	})
}

// agentFunc is an agent without state.
type agentFunc func(context.Context, Turn) (json.RawMessage, error)

func (f agentFunc) Join(context.Context, Seat) (Player, error) { return f, nil }
func (f agentFunc) Act(ctx context.Context, t Turn) (json.RawMessage, error) {
	return f(ctx, t)
}
func (f agentFunc) Close() error { return nil }

func TestActionMustMatchSchema(t *testing.T) {
	for _, answer := range []string{`{"by":"two"}`, `{"by":1,"cheat":true}`, `{}`, `[]`, `nonsense`} {
		reply := agentFunc(func(context.Context, Turn) (json.RawMessage, error) {
			return json.RawMessage(answer), nil
		})
		a := mustRun(t, raceIn(TurnBased{}, reply), Options{})
		if a.End != EndForfeit || a.Players["a"].Rejected != 1 {
			t.Errorf("%s: end %s, stats %+v", answer, a.End, a.Players["a"])
		}
	}
}

func TestSteppedRunsAreIdentical(t *testing.T) {
	s := raceIn(Dynamic{TickRate: 10, Duration: 10 * time.Second, Clock: Stepped{Latency: 250 * time.Millisecond}}, always(1), always(2))
	first := logText(t, mustRun(t, s, Options{Seed: 5}).Log)
	if second := logText(t, mustRun(t, s, Options{Seed: 5}).Log); first != second {
		t.Fatalf("two runs with one seed differ:\n%s\n%s", first, second)
	}
	if other := logText(t, mustRun(t, s, Options{Seed: 6}).Log); first == other {
		t.Fatal("another seed gave the same log")
	}
}

func TestSteppedLatency(t *testing.T) {
	for latency, want := range map[time.Duration]time.Duration{
		0:                      100 * time.Millisecond,
		1:                      200 * time.Millisecond,
		300 * time.Millisecond: 400 * time.Millisecond,
	} {
		a := mustRun(t, raceIn(Dynamic{
			TickRate: 10, Duration: 3 * time.Second, Clock: Stepped{Latency: latency},
		}, always(1)), Options{})
		if got := a.Players["a"].Delay; got != want {
			t.Errorf("latency %s: delay %s, want %s", latency, got, want)
		}
	}
}

func TestDecideEvery(t *testing.T) {
	a := mustRun(t, raceIn(Dynamic{
		TickRate: 10, Duration: 2 * time.Second, Clock: Stepped{}, DecideEvery: 5, Missing: RepeatLast,
	}, always(1)), Options{Seed: 2})
	if asked := countEvents(a.Log, EventObserve); asked != (a.Steps+4)/5 {
		t.Fatalf("asked %d times in %d ticks", asked, a.Steps)
	}
	var p podium
	if err := json.Unmarshal(a.Outcome, &p); err != nil || p.Pos["a"] != a.Steps {
		t.Fatalf("at %d after %d ticks, want one per tick", p.Pos["a"], a.Steps)
	}
}

// slow answers after a delay in real time.
func slow(d time.Duration) Agent {
	return agentFunc(func(ctx context.Context, _ Turn) (json.RawMessage, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(d):
			return json.RawMessage(`{"by":1}`), nil
		}
	})
}

// On the wall clock the world does not wait. On the stepped clock it does.
func TestClocks(t *testing.T) {
	run := func(t *testing.T, c Clock) (a Attempt) {
		synctest.Test(t, func(t *testing.T) {
			a = mustRun(t, raceIn(Dynamic{TickRate: 10, Duration: 3 * time.Second, Clock: c}, slow(950*time.Millisecond)), Options{Seed: 4})
		})
		return a
	}
	wall := run(t, WallClock{})
	if st := wall.Players["a"]; wall.End != EndLimit || wall.Steps != 30 || wall.Duration != 3*time.Second || st.Actions != 3 || st.Delay != time.Second {
		t.Errorf("wall clock: %s after %d ticks and %s, stats %+v", wall.End, wall.Steps, wall.Duration, st)
	}
	stepped := run(t, Stepped{})
	if st := stepped.Players["a"]; stepped.End != EndDone || st.Actions != stepped.Steps || st.IdleTicks != 0 {
		t.Errorf("stepped clock: %s after %d ticks, stats %+v", stepped.End, stepped.Steps, st)
	}
}

func TestDynamicTimeoutAndRejection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := mustRun(t, raceIn(Dynamic{
			TickRate: 10, Duration: time.Second, ActionTimeout: 250 * time.Millisecond,
		}, slow(time.Hour), always(9)), Options{})
		if st := a.Players["a"]; st.Missed != 3 || st.IdleTicks != 10 {
			t.Errorf("hanging player: %+v", st)
		}
		if st := a.Players["b"]; st.Rejected != 10 || st.Actions != 0 {
			t.Errorf("player with invalid actions: %+v", st)
		}
	})
}

func TestReplay(t *testing.T) {
	graded := 0
	for name, mode := range map[string]Mode{
		"turn-based": TurnBased{Retries: 1},
		"stepped":    Dynamic{TickRate: 10, Duration: 5 * time.Second, Clock: Stepped{}, Missing: RepeatLast, DecideEvery: 3},
		"wall clock": Dynamic{TickRate: 200, Duration: 100 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			s := raceIn(mode, always(1), always(2))
			s.Grader = GradeFunc(func(r Record) (Grade, error) {
				graded++
				return Grade{Score: float64(r.Steps)}, nil
			})
			a := mustRun(t, s, Options{Seed: 9})
			log, err := ReadLog(strings.NewReader(logText(t, a.Log)))
			if err != nil {
				t.Fatal(err)
			}
			again, err := s.Replay(t.Context(), log, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if again.End != a.End || again.Steps != a.Steps || string(again.Outcome) != string(a.Outcome) || again.Grade.Score != a.Grade.Score {
				t.Fatalf("replay gave %+v, the run was %+v", again, a)
			}
			for i, e := range log.Events {
				if e.Type == EventStep && len(e.Actions) > 0 {
					log.Events[i].Actions = nil
					break
				}
			}
			if _, err := s.Replay(t.Context(), log, Options{}); err == nil || !strings.Contains(err.Error(), "differs") {
				t.Fatalf("a changed log replayed: %v", err)
			}
		})
	}
	if graded != 6 {
		t.Fatalf("graded %d times, want 6", graded)
	}
}

func TestAttemptsStartClean(t *testing.T) {
	joined := 0
	counting := Script(func() func(track) (move, error) {
		joined++
		return func(o track) (move, error) {
			if o.Step == 0 && o.Me != 0 {
				return move{}, errors.New("the world remembers an earlier attempt")
			}
			return move{1}, nil
		}
	})
	r, err := raceIn(TurnBased{}, counting).Run(t.Context(), Options{Seed: 10, Attempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	if joined != 3 || len(r.Attempts) != 3 {
		t.Fatalf("%d joins in %d attempts", joined, len(r.Attempts))
	}
	for i, a := range r.Attempts {
		if a.Seed != 10+uint64(i) || a.Number != i+1 {
			t.Fatalf("attempt %d has number %d and seed %d", i+1, a.Number, a.Seed)
		}
	}
}

func TestCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		r, err := raceIn(TurnBased{ActionTimeout: time.Hour}, slow(time.Hour)).Run(ctx, Options{Attempts: 5})
		if !errors.Is(err, context.DeadlineExceeded) || len(r.Attempts) != 1 || r.Attempts[0].End != EndError || r.Attempts[0].Grade != nil {
			t.Fatalf("err %v, result %+v", err, r)
		}
	})
}

func role(name string) Process { return Process{Command: []string{name}, Image: "test"} }

func TestProcesses(t *testing.T) {
	b := newLocalBackend()
	s := raceIn(TurnBased{Retries: 1}, role("walker"), role("chatty"))
	s.World = InSandbox[move, track](role("world"))
	s.Grader = GradeProcess(role("grader"))
	a := mustRun(t, s, Options{Seed: 1, Backend: b})
	if a.End != EndDone || !a.Grade.Pass || a.Grade.Score != float64(a.Steps) {
		t.Fatalf("end %s, grade %+v", a.End, a.Grade)
	}
	if st := a.Players["b"]; st.Rejected != a.Steps || st.Actions != a.Steps {
		t.Errorf("chatty player: %+v", st)
	}
	if want := []string{"world", "a", "b", "grader"}; !slices.Equal(b.started, want) {
		t.Errorf("started %v, want %v", b.started, want)
	}
	// The grader must start only after everything else is gone.
	if len(b.stopped) != 4 || b.stopped[3] != "grader" {
		t.Errorf("stopped %v", b.stopped)
	}
	if _, err := s.Replay(t.Context(), a.Log, Options{Backend: b}); err != nil {
		t.Errorf("replay with a sandboxed world: %v", err)
	}
}

func TestProcessCrash(t *testing.T) {
	a := mustRun(t, raceIn(TurnBased{}, role("crash")), Options{Backend: newLocalBackend()})
	if a.End != EndForfeit || a.Players["a"].Left != "exited with code 3: boom" {
		t.Fatalf("end %s, left %q", a.End, a.Players["a"].Left)
	}
}

// A broken service is the simulation's fault, so nobody is graded on it.
func TestServiceCrashIsNotGraded(t *testing.T) {
	s := raceIn(TurnBased{}, slow(500*time.Millisecond))
	crashing := role("crash")
	crashing.Name = "shop"
	s.Services = []Process{crashing}
	s.Grader = GradeFunc(func(Record) (Grade, error) { return Grade{Pass: true}, nil })
	r, err := s.Run(t.Context(), Options{Backend: newLocalBackend()})
	if err == nil || !strings.Contains(err.Error(), "service \"shop\" ended") || r.Attempts[0].Grade != nil {
		t.Fatalf("err %v, grade %+v", err, r.Attempts[0].Grade)
	}
}

// An answer to a turn that timed out must not count for the next turn.
func TestLateAnswerIsDropped(t *testing.T) {
	a := mustRun(t, raceIn(TurnBased{ActionTimeout: 300 * time.Millisecond, Missing: NoOp, MaxSteps: 2}, role("late")),
		Options{Backend: newLocalBackend()})
	var p podium
	if err := json.Unmarshal(a.Outcome, &p); err != nil {
		t.Fatal(err)
	}
	if st := a.Players["a"]; st.Missed != 1 || st.Actions != 1 || p.Pos["a"] != 1 {
		t.Fatalf("at %d, stats %+v", p.Pos["a"], st)
	}
}

func TestBackendMustConfirmEverything(t *testing.T) {
	b := newLocalBackend()
	all := b.claims()
	b.claims = func() []backend.Protection {
		return slices.DeleteFunc(slices.Clone(all), func(p backend.Protection) bool { return p.Name == backend.Network })
	}
	r, err := raceIn(TurnBased{}, role("walker")).Run(t.Context(), Options{Backend: b, Attempts: 3})
	var unavailable *backend.UnavailableError
	if !errors.As(err, &unavailable) || unavailable.Protection != backend.Network {
		t.Fatalf("err = %v", err)
	}
	if len(r.Attempts) != 1 || r.Attempts[0].Steps != 0 || len(b.stopped) != 1 {
		t.Fatalf("attempts %d, steps %d, stopped %v", len(r.Attempts), r.Attempts[0].Steps, b.stopped)
	}
}

func TestValidate(t *testing.T) {
	good := raceIn(TurnBased{}, always(1))
	for want, change := range map[string]func(*Simulation[move, track]){
		"Mode is required":     func(s *Simulation[move, track]) { s.Mode = nil },
		"World is required":    func(s *Simulation[move, track]) { s.World = nil },
		"at least one":         func(s *Simulation[move, track]) { s.Participants = nil },
		"used twice":           func(s *Simulation[move, track]) { s.Participants = append(s.Participants, s.Participants[0]) },
		"Duration is required": func(s *Simulation[move, track]) { s.Mode = Dynamic{TickRate: 1} },
		"no Image or RootFS":   func(s *Simulation[move, track]) { s.Services = []Process{{Name: "x", Command: []string{"x"}}} },
		"must be host:port": func(s *Simulation[move, track]) {
			s.Services = []Process{{Name: "x", Command: []string{"x"}, Image: "i", Access: Access{Connect: []string{"example.com"}}}}
		},
		"managed by the sandbox": func(s *Simulation[move, track]) {
			s.Services = []Process{{Name: "x", Command: []string{"x"}, Image: "i", Access: Access{Write: []string{"/proc/self"}}}}
		},
		"not in Simulation.Private": func(s *Simulation[move, track]) {
			s.Services = []Process{{Name: "x", Command: []string{"x"}, Image: "i", Access: Access{Read: []string{"/answers"}}}}
		},
	} {
		s := good
		s.Participants = slices.Clone(good.Participants)
		change(&s)
		if err := s.Validate(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want an error about %q, got %v", want, err)
		}
	}
	if err := good.Validate(); err != nil {
		t.Error(err)
	}
}

func TestPrivatePathsAreHiddenByDefault(t *testing.T) {
	d := boxDefaults{image: "i", private: []string{"/answers", "/maps"}, peers: []string{"shop"}}
	spec, err := Process{Command: []string{"x"}, Access: Access{
		Read: []string{"/maps"}, Connect: []string{"shop:80", "example.com:443"},
	}}.spec("x", d)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(spec.Hide, []string{"/answers"}) {
		t.Errorf("hides %v", spec.Hide)
	}
	if !spec.Connect[0].Process || spec.Connect[1].Process {
		t.Errorf("connect %+v", spec.Connect)
	}
}
