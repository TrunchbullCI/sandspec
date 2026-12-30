package sim

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/TrunchbullCI/sandspec/backend"
	"github.com/TrunchbullCI/sandspec/sandbox"
)

// Options are the choices of one run rather than of the simulation.
type Options struct {
	// Seed is the seed of the first attempt. Attempt n uses Seed+n-1.
	Seed uint64
	// Attempts defaults to 1. They run one after another, each from a clean
	// state.
	Attempts int
	// Agents replaces the agents of the named participants, for example to
	// run the same simulation with another model.
	Agents map[string]Agent
	// Backend starts sandboxes. It defaults to backend.Default().
	Backend backend.Backend
	// Keep leaves the sandbox of a Scenario running after the last attempt.
	Keep bool
}

// Result holds every attempt of a run.
type Result struct {
	Simulation string    `json:"simulation"`
	Attempts   []Attempt `json:"attempts"`
}

// End says why an attempt ended.
type End string

const (
	EndDone    End = "done"    // the world finished
	EndLimit   End = "limit"   // MaxSteps or Duration ran out
	EndForfeit End = "forfeit" // a participant failed to act
	EndError   End = "error"   // the attempt broke and has no grade
)

// Attempt is the outcome of one attempt.
type Attempt struct {
	Number   int      `json:"number"`
	Seed     uint64   `json:"seed"`
	End      End      `json:"end"`
	Forfeits []string `json:"forfeits,omitempty"`
	Steps    int      `json:"steps"`
	// Grade is nil when there is no grader or the attempt broke.
	Grade     *Grade                   `json:"grade,omitempty"`
	Outcome   json.RawMessage          `json:"outcome,omitempty"`
	Players   map[string]PlayerStats   `json:"players"`
	Processes map[string]ProcessReport `json:"processes,omitempty"`
	// Overruns counts ticks that began more than one tick late because the
	// machine or the world was too slow. A wall-clock result with many of
	// them is not a fair measurement.
	Overruns int `json:"overruns,omitempty"`
	// Harnesses, Connections and Transcript are set by a Scenario.
	Harnesses   map[string]sandbox.HarnessResult `json:"harnesses,omitempty"`
	Connections []sandbox.Connection             `json:"-"`
	Transcript  []sandbox.RunEvent               `json:"-"`
	// Recording is nil without [Scenario.Views], or if play never began.
	Recording *Recording    `json:"-"`
	Duration  time.Duration `json:"duration_ns"`
	Log       *Log          `json:"-"`
	Err       error         `json:"-"`

	scene *scene // of a Scenario
}

// PlayerStats counts what one participant did.
type PlayerStats struct {
	Actions  int `json:"actions"`  // accepted by the world
	Rejected int `json:"rejected"` // invalid answers
	Missed   int `json:"missed"`   // decisions that timed out
	// IdleTicks counts dynamic ticks that had no new action to apply.
	IdleTicks int `json:"idle_ticks,omitempty"`
	// Delay is the mean simulated time from an observation to the tick that
	// applied the action. Dynamic only.
	Delay time.Duration `json:"delay_ns,omitempty"`
	// Left says why the participant dropped out.
	Left  string `json:"left,omitempty"`
	Usage *Usage `json:"usage,omitempty"`
}

// ProcessReport describes one sandbox after it ended.
type ProcessReport struct {
	Image    string               `json:"image"`
	Enforced []backend.Protection `json:"enforced"`
	Exit     string               `json:"exit"`
	Stderr   string               `json:"stderr,omitempty"`
}

// Validate reports every mistake it can find without running anything.
func (s Simulation[A, O]) Validate() error {
	errs := []error{s.validate()}
	d := s.boxDefaults()
	check := func(name string, p Process) {
		_, err := p.spec(name, d)
		errs = append(errs, err)
	}
	if w, ok := s.World.(inSandbox[A, O]); ok {
		check(worldName, w.process)
	}
	for _, p := range s.Services {
		check(p.Name, p)
	}
	for _, p := range s.Participants {
		if proc, ok := p.Agent.(Process); ok {
			check(p.Name, proc)
		}
	}
	if g, ok := s.Grader.(gradeProcess); ok {
		check(graderName, g.process)
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("simulation %q: %w", s.Name, err)
	}
	return nil
}

// Run plays the simulation. The error is not nil if any attempt broke; the
// result still holds what happened. A participant that plays badly, times out
// or crashes is a result, not an error.
func (s Simulation[A, O]) Run(ctx context.Context, o Options) (*Result, error) {
	s, err := s.withAgents(o.Agents)
	if err != nil {
		return nil, err
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	schema, err := actionSchema[A]()
	if err != nil {
		return nil, err
	}
	session := newLazySession(o.Backend)
	defer session.Close()

	result := &Result{Simulation: s.Name}
	var errs []error
	for i := range max(o.Attempts, 1) {
		a := s.attempt(ctx, session, schema, i+1, o.Seed+uint64(i))
		result.Attempts = append(result.Attempts, a)
		if a.Err == nil {
			continue
		}
		errs = append(errs, fmt.Errorf("attempt %d: %w", a.Number, a.Err))
		var unavailable *backend.UnavailableError
		if ctx.Err() != nil || errors.As(a.Err, &unavailable) {
			break
		}
	}
	return result, errors.Join(errs...)
}

func (s Simulation[A, O]) withAgents(agents map[string]Agent) (Simulation[A, O], error) {
	used := 0
	participants := make([]Participant, len(s.Participants))
	for i, p := range s.Participants {
		if a, ok := agents[p.Name]; ok {
			p.Agent = a
			used++
		}
		participants[i] = p
	}
	if used != len(agents) {
		return s, fmt.Errorf("simulation %q: Options.Agents names an unknown participant", s.Name)
	}
	s.Participants = participants
	return s, nil
}

func (s Simulation[A, O]) players() []string {
	var names []string
	for _, p := range s.Participants {
		names = append(names, p.Name)
	}
	return names
}

func (s Simulation[A, O]) attempt(ctx context.Context, session backend.Session, schema *schema, number int, seed uint64) Attempt {
	began := time.Now()
	a := Attempt{Number: number, Seed: seed, Processes: map[string]ProcessReport{}}
	a.Log = &Log{
		Format: logFormat, Simulation: s.Name, Version: s.Version,
		Mode: s.Mode.String(), Seed: seed, Players: s.players(),
	}
	defaults := s.boxDefaults()

	l := &launcher{session: session, defaults: defaults}
	m := &match[A, O]{log: a.Log, schema: schema, began: began}
	err := s.play(ctx, l, m)
	reports, stopErr := l.stop()
	for name, r := range reports {
		a.Processes[name] = r
	}
	a.End, a.Forfeits, a.Steps, a.Outcome = m.end, m.forfeits, m.steps, m.outcome
	a.Players, a.Overruns = m.stats(s.Mode), m.overruns

	if err = errors.Join(err, stopErr); err == nil && s.Grader != nil {
		gl := &launcher{session: session, defaults: defaults}
		var grade Grade
		grade, err = s.Grader.grade(ctx, a.record(s.Name, s.Version), gl)
		reports, stopErr := gl.stop()
		if r, ok := reports[graderName]; ok {
			a.Processes[graderName] = r
		}
		if err = errors.Join(err, stopErr); err == nil {
			a.Grade = &grade
			m.add(Event{Type: EventGrade, Grade: &grade})
		}
	}
	if err != nil {
		a.End, a.Err = EndError, err
	}
	a.Duration = time.Since(began)
	return a
}

func (a *Attempt) record(name, version string) Record {
	return Record{
		Simulation: name, Version: version, Seed: a.Seed, End: a.End,
		Forfeits: a.Forfeits, Steps: a.Steps, Outcome: a.Outcome,
		Players: a.Players, Events: a.Log.Events,
	}
}

func (s Simulation[A, O]) play(ctx context.Context, l *launcher, m *match[A, O]) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	world, err := s.World.open(ctx, l)
	if err != nil {
		return err
	}
	m.world = world
	var services []*box
	for _, p := range s.Services {
		b, err := l.start(ctx, p.Name, p)
		if err != nil {
			return err
		}
		services = append(services, b)
	}
	defer func() {
		cancel()
		m.acting.Wait()
		for _, seat := range m.seats {
			seat.player.Close()
		}
	}()
	for _, p := range s.Participants {
		player, err := p.Agent.Join(ctx, Seat{
			Player: p.Name, Players: s.players(), Instructions: p.Instructions,
			ActionSchema: m.schema.text, launcher: l,
		})
		if err != nil {
			return fmt.Errorf("participant %q: %w", p.Name, err)
		}
		m.seats = append(m.seats, &seat{name: p.Name, player: player})
	}
	if err := m.reset(Setup{Seed: m.log.Seed, Players: s.players()}); err != nil {
		return err
	}
	switch mode := s.Mode.(type) {
	case TurnBased:
		err = m.playTurns(ctx, mode.withDefaults())
	case Dynamic:
		err = m.playDynamic(ctx, mode.withDefaults())
	default:
		err = fmt.Errorf("unknown mode %T", mode)
	}
	if err != nil {
		return err
	}
	for _, b := range services {
		select {
		case <-b.proc.Done():
			return fmt.Errorf("service %q ended during the attempt: %s", b.name, b.proc.Exit())
		default:
		}
	}
	m.add(Event{Type: EventEnd, Reason: string(m.end), Forfeits: m.forfeits, Outcome: m.outcome})
	return nil
}

type schema struct {
	text     json.RawMessage
	resolved *jsonschema.Resolved
}

func actionSchema[A any]() (*schema, error) {
	s, err := jsonschema.For[A](nil)
	if err != nil {
		return nil, fmt.Errorf("action type: %w", err)
	}
	resolved, err := s.Resolve(nil)
	if err != nil {
		return nil, fmt.Errorf("action type: %w", err)
	}
	text, err := json.Marshal(s)
	return &schema{text, resolved}, err
}

// lazySession opens the backend when the first process starts, so a
// simulation without processes needs no sandbox.
type lazySession struct {
	backend backend.Backend

	mu      sync.Mutex
	session backend.Session
}

func newLazySession(b backend.Backend) *lazySession {
	if b == nil {
		b = backend.Default()
	}
	return &lazySession{backend: b}
}

func (s *lazySession) Start(ctx context.Context, spec backend.Spec) (backend.Process, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.session == nil {
		session, err := s.backend.Open(ctx)
		if err != nil {
			return nil, err
		}
		s.session = session
	}
	return s.session.Start(ctx, spec)
}

func (s *lazySession) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.session == nil {
		return nil
	}
	return s.session.Close()
}
