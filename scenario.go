package sim

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/TrunchbullCI/sandspec/internal/redact"
	"github.com/TrunchbullCI/sandspec/sandbox"
)

// Scenario is a simulation in a declared sandbox: agents run commands in it
// while things happen to it. In [TurnBased] mode an agent runs a command and
// then the world responds. In [Dynamic] mode the sandbox keeps running while
// the agent thinks.
type Scenario struct {
	Name string
	// Version is for people, such as "3". Results also have a fingerprint of
	// the source, which changes by itself.
	Version string
	Sandbox *sandbox.Sandbox
	Mode    Mode
	// Goal is what every participant is asked to do, whichever agent it is.
	// Instructions of a [Participant] are added to it.
	Goal string
	// Participants need a User with Agent set in the sandbox. Their Agent
	// acts with [Command] and sees a [Screen], or is a [Harness].
	Participants []Participant
	Events       []Happening
	// Checks are sampled after every turn or tick.
	Checks []Check
	// Views are filmed for people who look at the results.
	Views  []View
	Grader Inspect
	// CommandTimeout limits each command. The default is one minute.
	CommandTimeout time.Duration
}

// Command is what an agent does.
type Command struct {
	Run  string `json:"run,omitempty" jsonschema:"a script for /bin/sh; leave it out to look again without doing anything"`
	Done bool   `json:"done,omitempty" jsonschema:"set when there is nothing left to do"`
}

// Screen is what an agent sees.
type Screen struct {
	// Seconds since the start, by the simulation's clock.
	Seconds float64 `json:"seconds"`
	// Running is set while the last command has not ended. Another one is
	// refused until then.
	Running bool   `json:"running,omitempty"`
	Command string `json:"command,omitempty"`
	Output  string `json:"output,omitempty"`
	Exit    string `json:"exit,omitempty"`
}

// maxScreen is how much of a command's output an agent sees: the end of it.
const maxScreen = 16 << 10

// Do is something that happens to a sandbox, done as root.
type Do func(context.Context, *sandbox.Live) error

// Happening is a scheduled [Do]. With no Turn, At or When it happens before
// the agents start, so it is how to break something for them to fix.
type Happening struct {
	Name string
	Do   Do
	Turn int                 // after that turn; TurnBased only
	At   time.Duration       // simulated time; Dynamic only
	When func(Progress) bool // the first time it is true, after At or Turn
}

// Progress is what a When condition can look at.
type Progress struct {
	Steps   int
	Elapsed time.Duration
	Checks  map[string]CheckRecord
}

// Passing is true once a check has passed without a break for a while.
func Passing(check string, during time.Duration) func(Progress) bool {
	return func(p Progress) bool {
		c := p.Checks[check]
		return c.Total > 0 && c.Failure == "" && p.Elapsed-c.Since >= during
	}
}

// Check probes the sandbox from outside.
type Check struct {
	Name  string
	Probe Do // an error means it failed
}

// CheckRecord sums up a check.
type CheckRecord struct {
	Passed  int           `json:"passed"`
	Total   int           `json:"total"`
	Failure string        `json:"failure,omitempty"` // of the last sample
	Since   time.Duration `json:"since_ns"`          // when it last changed
}

// Inspect grades a finished attempt. It runs in your program after the agents
// have stopped, and can look at the sandbox as root.
type Inspect func(context.Context, *sandbox.Live, Record) (Grade, error)

// scenarioOutcome is recorded with every step.
type scenarioOutcome struct {
	Happened []string               `json:"happened,omitempty"`
	Checks   map[string]CheckRecord `json:"checks,omitempty"`
}

// Uptime is the share of samples a scenario's check passed, from 0 to 1.
func (r Record) Uptime(check string) float64 {
	var o scenarioOutcome
	if r.DecodeOutcome(&o) != nil || o.Checks[check].Total == 0 {
		return 0
	}
	c := o.Checks[check]
	return float64(c.Passed) / float64(c.Total)
}

// Exec runs a script as root.
func Exec(script string) Do {
	return func(ctx context.Context, l *sandbox.Live) error {
		_, err := l.Shell(ctx, script)
		return err
	}
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// KillService kills a service's processes, as a crash would. Its Restart
// setting decides what follows.
func KillService(name string) Do {
	// systemd 255 can say this once every process has got the signal: it goes on
	// to their threads, and tries to open those like processes.
	return Exec("said=$(LC_ALL=C systemctl kill --signal=KILL " + shellQuote(name) + ` 2>&1) && exit
case $said in *"auxiliary processes: Invalid argument"*) ;; *) echo "$said" >&2; exit 1 ;; esac`)
}

// StopService stops a service. An agent that starts it at the same moment does
// not cancel the stop.
func StopService(name string) Do {
	return Exec("systemctl stop --job-mode=replace-irreversibly " + shellQuote(name))
}

// FillDisk writes a file of a size, or as much of it as fits.
func FillDisk(path string, bytes int64) Do {
	return Exec("head -c " + strconv.FormatInt(bytes, 10) + " /dev/zero > " + shellQuote(path) + " 2>/dev/null || true")
}

// ChangeNetwork replaces the network rules, for example with an empty
// [sandbox.Network] to cut the sandbox off.
func ChangeNetwork(n sandbox.Network) Do {
	return func(ctx context.Context, l *sandbox.Live) error { return l.SetNetwork(ctx, n) }
}

// ChangeProxy replaces the rules of a proxy or of a harness, as
// [sandbox.Live.SetProxyRules] does. sandbox.Deny("/*") takes the service away.
func ChangeProxy(name string, rules ...sandbox.ProxyRule) Do {
	return func(ctx context.Context, l *sandbox.Live) error { return l.SetProxyRules(ctx, name, rules...) }
}

// Traffic is a burst of web requests from outside.
type Traffic struct {
	Port     int
	Path     string
	Requests int
	AtOnce   int // 8 by default
}

// Send makes the requests. How they are answered is for a [Check] to say.
func (t Traffic) Send(ctx context.Context, l *sandbox.Live) error {
	slots := make(chan struct{}, max(t.AtOnce, 8))
	var wg sync.WaitGroup
	for range t.Requests {
		slots <- struct{}{}
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			_, _ = l.Get(ctx, t.Port, t.Path)
			<-slots
		})
	}
	wg.Wait()
	return ctx.Err()
}

// HTTPGet passes when a page answers 200.
func HTTPGet(port int, path string) Do {
	return func(ctx context.Context, l *sandbox.Live) error {
		page, err := l.Get(ctx, port, path)
		if err == nil && page.Status != 200 {
			err = fmt.Errorf("status %d", page.Status)
		}
		return err
	}
}

// Harness is an agent that runs a harness declared in the sandbox: "codex",
// "claude-code", or the Name of your own. It works on its own until it is done, so it takes one turn, or acts
// throughout a [Dynamic] scenario with a [WallClock].
type Harness string

// Join reports a mistake: a Harness only works in a [Scenario].
func (h Harness) Join(context.Context, Seat) (Player, error) {
	return nil, errors.New("a Harness agent needs a Scenario")
}

type harnessAgent struct {
	name  string
	world *scenarioWorld
}

func (h harnessAgent) Join(context.Context, Seat) (Player, error) { return h, nil }

func (h harnessAgent) Act(ctx context.Context, t Turn) (json.RawMessage, error) {
	r, err := h.world.live.RunHarness(ctx, h.name, io.Discard)
	h.world.mu.Lock()
	h.world.harnesses[h.name] = r
	h.world.mu.Unlock()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(Command{Done: true})
}

func (h harnessAgent) Close() error { return nil }

func (h harnessAgent) Usage() Usage {
	h.world.mu.Lock()
	defer h.world.mu.Unlock()
	r := h.world.harnesses[h.name]
	return Usage{Requests: r.Requests, InputTokens: r.InputTokens, OutputTokens: r.OutputTokens}
}

const probeTimeout = 2 * time.Second

// ready passes the goal on to the agents.
func (s Scenario) ready() Scenario {
	s.Participants = slices.Clone(s.Participants)
	for i, p := range s.Participants {
		name, ok := p.Agent.(Harness)
		if !ok {
			s.Participants[i].Instructions = paragraphs(s.Goal, p.Instructions)
			continue
		}
		if s.Sandbox == nil {
			continue
		}
		if h, ok := s.Sandbox.Harness(string(name)); ok {
			h.Goal = paragraphs(cmp.Or(s.Goal, h.Goal), p.Instructions)
			s.Sandbox = s.Sandbox.Without(string(name)).With(h)
		}
		s.Participants[i].Instructions = ""
	}
	s.Goal = ""
	return s
}

func paragraphs(parts ...string) string {
	return strings.Join(slices.DeleteFunc(parts, func(s string) bool { return strings.TrimSpace(s) == "" }), "\n\n")
}

// CheckKeys reports API keys that cannot be read, before anything costs money.
func (s Scenario) CheckKeys() error {
	errs := []error{s.Sandbox.CheckKeys()}
	for _, p := range s.Participants {
		if m, ok := p.Agent.(Model); ok && (m.BaseURL == "" || m.Name == "") {
			errs = append(errs, fmt.Errorf("participant %q: Model needs BaseURL and Name", p.Name))
		} else if ok && m.KeyEnv != "" && os.Getenv(m.KeyEnv) == "" {
			errs = append(errs, fmt.Errorf("participant %q: the environment variable %s is not set", p.Name, m.KeyEnv))
		}
	}
	return errors.Join(errs...)
}

// Validate reports every mistake it can find without running anything.
func (s Scenario) Validate() error {
	s = s.ready()
	var errs []error
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	if s.Sandbox == nil {
		fail("Sandbox is required")
	} else if err := s.Sandbox.Check(); err != nil {
		errs = append(errs, err)
	}
	if s.Grader == nil {
		fail("Grader is required")
	}
	_, turns := s.Mode.(TurnBased)
	d, dynamic := s.Mode.(Dynamic)
	for _, e := range s.Events {
		switch {
		case e.Do == nil:
			fail("event %q has no Do", e.Name)
		case e.Turn != 0 && !turns:
			fail("event %q has a Turn, which only TurnBased has; use At", e.Name)
		case e.At != 0 && !dynamic:
			fail("event %q has a time, which only Dynamic has; use Turn", e.Name)
		case dynamic && e.At > d.Duration:
			fail("event %q comes after the end", e.Name)
		}
	}
	errs = append(errs, s.checkViews()...)
	seen := map[string]bool{}
	for _, c := range s.Checks {
		if c.Name == "" || c.Probe == nil || seen[c.Name] {
			fail("check %q needs a name of its own and a Probe", c.Name)
		}
		seen[c.Name] = true
	}
	for _, p := range s.Participants {
		if s.Sandbox != nil && !slices.Contains(s.Sandbox.Agents(), p.User) {
			fail("participant %q: User must name a User with Agent set, not %q", p.Name, p.User)
		}
		if h, ok := p.Agent.(Harness); ok && s.Sandbox != nil {
			if all := s.Sandbox.Harnesses(); !slices.Contains(all, string(h)) {
				fail("participant %q: the sandbox declares no harness %q, only %q", p.Name, string(h), all)
			} else if d, _ := s.Sandbox.Harness(string(h)); d.Goal == "" {
				fail("Goal is required")
			}
		}
		if _, ok := p.Agent.(Harness); ok && dynamic && d.withDefaults().Clock != (WallClock{}) {
			fail("participant %q: a harness cannot be paused while it thinks, so it needs the WallClock", p.Name)
		}
	}
	if s.Mode != nil {
		errs = append(errs, s.simulation(&scenarioWorld{}).validate())
	} else {
		fail("Mode is required: TurnBased{...} or Dynamic{...}")
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("scenario %q: %w", s.Name, err)
	}
	return nil
}

// simulation turns the scenario into one the engine plays.
func (s Scenario) simulation(w *scenarioWorld) Simulation[Command, Screen] {
	limit := s.CommandTimeout
	if limit == 0 {
		limit = time.Minute
	}
	w.scenario, w.commandTimeout = s, limit
	sim := Simulation[Command, Screen]{
		Name: s.Name, Version: s.Version, Mode: s.Mode,
		World: InProcess(func() World[Command, Screen] { return w }),
	}
	for _, p := range s.Participants {
		if h, ok := p.Agent.(Harness); ok {
			p.Agent = harnessAgent{string(h), w}
			// A harness has its own time limit.
			switch m := sim.Mode.(type) {
			case TurnBased:
				m.ActionTimeout = 24 * time.Hour
				sim.Mode = m
			case Dynamic:
				m.ActionTimeout = 24 * time.Hour
				sim.Mode = m
			}
		} else {
			p.Instructions = strings.TrimSpace(p.Instructions + "\n\nYou work in a Linux sandbox as the user " + p.User +
				", without root. Every command starts in your home directory in a new shell.")
		}
		sim.Participants = append(sim.Participants, p)
	}
	return sim
}

// Run brings the sandbox up on a host and plays the scenario. Every attempt
// starts from a clean copy. The host itself is not removed.
func (s Scenario) Run(ctx context.Context, host sandbox.Host, o Options, up sandbox.Options) (*Result, error) {
	participants := slices.Clone(s.Participants)
	for i, p := range participants {
		if a, ok := o.Agents[p.Name]; ok {
			participants[i].Agent = a
		}
	}
	s.Participants, o.Agents = participants, nil
	if err := s.Validate(); err != nil {
		return nil, err
	}
	s = s.ready()
	f := newFilm(ctx, s)
	live, err := s.Sandbox.Up(ctx, host, up)
	if err != nil {
		f.developed()
		return nil, err
	}
	defer func() {
		if o.Keep {
			live.Close()
			return
		}
		live.Down(context.WithoutCancel(ctx))
	}()
	result := &Result{Simulation: s.Name}
	var errs []error
	for i := range max(o.Attempts, 1) {
		if i > 0 {
			f = newFilm(ctx, s)
		}
		w := &scenarioWorld{ctx: ctx, live: live, fresh: i == 0, film: f, harnesses: map[string]sandbox.HarnessResult{}}
		w.scene.asked, w.scene.stage = time.Now(), "sandbox"
		f.ready()
		sim := s.simulation(w)
		sim.Grader = GradeFunc(func(r Record) (Grade, error) {
			err := w.finish()
			f.end()
			if err != nil {
				return Grade{}, err
			}
			w.scene.stage = "grade"
			grade, err := s.Grader(ctx, live, r)
			// A grader takes a lost connection for a failed repair.
			if lost := live.Ping(ctx); lost != nil && err == nil {
				err = fmt.Errorf("the grader could not finish: %w", lost)
			}
			return grade, err
		})
		one, err := sim.Run(ctx, Options{Seed: o.Seed + uint64(i), Backend: o.Backend})
		recording := f.developed()
		if one == nil {
			return result, err
		}
		a := one.Attempts[0]
		a.Number, a.Recording = i+1, recording
		if len(w.harnesses) > 0 {
			a.Harnesses = w.harnesses
		}
		if err != nil {
			a.Err = errors.Join(a.Err, w.finish())
		}
		a.scene = w.scene.complete(ctx, live, &a)
		// Nobody who gets this may have to think of the secrets in it.
		secrets := live.Secrets()
		for _, p := range s.Participants {
			if m, ok := p.Agent.(Model); ok && m.KeyEnv != "" {
				secrets = append(secrets, os.Getenv(m.KeyEnv))
			}
		}
		a.clean(redact.New(secrets))
		result.Attempts = append(result.Attempts, a)
		if a.Err != nil {
			errs = append(errs, fmt.Errorf("attempt %d: %w", i+1, a.Err))
		}
		if ctx.Err() != nil {
			break
		}
	}
	return result, errors.Join(errs...)
}

// scenarioWorld plays a scenario's sandbox as a [World].
type scenarioWorld struct {
	scenario       Scenario
	commandTimeout time.Duration
	ctx            context.Context
	live           *sandbox.Live
	fresh          bool // nothing has happened since Up

	attempt context.Context
	cancel  context.CancelFunc
	work    sync.WaitGroup
	elapsed time.Duration
	steps   int
	fired   []bool

	mu        sync.Mutex
	screens   map[string]*Screen
	happened  []string
	checks    map[string]CheckRecord
	probing   map[string]bool
	harnesses map[string]sandbox.HarnessResult
	queue     []Happening // for the goroutine that makes things happen
	busy      bool
	err       error
	left      map[string]bool
	scene     scene
	film      *film
}

func (w *scenarioWorld) stepped() bool {
	d, ok := w.scenario.Mode.(Dynamic)
	return ok && d.withDefaults().Clock != (WallClock{})
}

func (w *scenarioWorld) turnBased() bool {
	_, ok := w.scenario.Mode.(TurnBased)
	return ok
}

func (w *scenarioWorld) Reset(s Setup) (Status, error) {
	if !w.fresh {
		if err := w.live.Reset(w.ctx); err != nil {
			return Status{}, err
		}
	}
	w.fresh = false
	w.scene.stage = "play"
	w.attempt, w.cancel = context.WithCancel(w.ctx)
	w.fired = make([]bool, len(w.scenario.Events))
	w.screens, w.checks, w.probing, w.left = map[string]*Screen{}, map[string]CheckRecord{}, map[string]bool{}, map[string]bool{}
	for _, p := range s.Players {
		w.screens[p] = &Screen{}
	}
	for i, e := range w.scenario.Events {
		if e.Turn == 0 && e.At == 0 && e.When == nil {
			w.fired[i] = true
			if err := w.happen(e); err != nil {
				return Status{}, err
			}
		}
	}
	if w.stepped() {
		if err := w.live.Freeze(w.ctx); err != nil {
			return Status{}, err
		}
	}
	w.scene.began = time.Now()
	w.film.start(w.ctx, w.live)
	return w.status(), nil
}

func (w *scenarioWorld) happen(e Happening) error {
	if err := e.Do(w.attempt, w.live); err != nil {
		return fmt.Errorf("event %q: %w", e.Name, err)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.happened = append(w.happened, e.Name)
	w.scene.add(moment{kind: "event", name: e.Name})
	return nil
}

func (w *scenarioWorld) status() Status {
	w.mu.Lock()
	defer w.mu.Unlock()
	var due []string
	for _, p := range w.scenario.Participants {
		if !w.left[p.Name] {
			due = append(due, p.Name)
		}
	}
	checks := map[string]CheckRecord{}
	for k, v := range w.checks {
		checks[k] = v
	}
	return Status{Due: due, Done: len(due) == 0 && w.turnBased(), Outcome: scenarioOutcome{Happened: slices.Clone(w.happened), Checks: checks}}
}

func (w *scenarioWorld) Observe(player string) (Screen, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := *w.screens[player]
	s.Seconds = w.elapsed.Seconds()
	return s, nil
}

func (w *scenarioWorld) Check(player string, c Command) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.screens[player].Running && c.Run != "" {
		return errors.New("your last command is still running")
	}
	return nil
}

func (w *scenarioWorld) user(player string) string {
	for _, p := range w.scenario.Participants {
		if p.Name == player {
			return p.User
		}
	}
	return ""
}

func (w *scenarioWorld) start(player string, c Command) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if c.Done {
		w.left[player] = true
	}
	if c.Run == "" {
		return
	}
	*w.screens[player] = Screen{Running: true, Command: c.Run}
	w.work.Go(func() {
		out := &screenTail{}
		r, err := w.live.Run(w.attempt, sandbox.Cmd{User: w.user(player), Shell: c.Run, Stdout: out, Stderr: out, Timeout: w.commandTimeout})
		w.mu.Lock()
		defer w.mu.Unlock()
		if err != nil {
			if w.attempt.Err() == nil {
				w.err = errors.Join(w.err, fmt.Errorf("command of %q: %w", player, err))
			}
			return
		}
		*w.screens[player] = Screen{Command: c.Run, Output: out.String(), Exit: r.Exit.String()}
	})
}

// screenTail keeps the end of a command's output.
type screenTail struct {
	mu  sync.Mutex
	buf []byte
	cut bool
}

func (t *screenTail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - maxScreen; over > 0 {
		t.buf, t.cut = t.buf[over:], true
	}
	return len(p), nil
}

func (t *screenTail) String() string {
	text := strings.ToValidUTF8(string(t.buf), "?")
	if t.cut {
		return "[...]" + text
	}
	return text
}

func (w *scenarioWorld) Step(s Step[Command]) (Status, error) {
	w.steps, w.elapsed = s.Number, w.elapsed+s.Delta
	if w.stepped() {
		if err := w.live.Thaw(w.ctx); err != nil {
			return Status{}, err
		}
	}
	began := time.Now()
	for _, p := range w.scenario.Participants {
		if c, ok := s.Actions[p.Name]; ok {
			w.start(p.Name, c)
		}
	}
	var err error
	if w.turnBased() {
		w.work.Wait()
	}
	if w.turnBased() || w.stepped() {
		for _, e := range w.due() {
			err = errors.Join(err, w.happen(e))
		}
		w.probe(true)
	} else {
		w.schedule(w.due())
		w.probe(false)
	}
	if w.stepped() {
		time.Sleep(s.Delta - time.Since(began))
		err = errors.Join(err, w.live.Freeze(w.ctx))
	}
	w.mu.Lock()
	err = errors.Join(err, w.err)
	w.mu.Unlock()
	return w.status(), err
}

// due returns the events whose time has come.
func (w *scenarioWorld) due() []Happening {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := Progress{Steps: w.steps, Elapsed: w.elapsed, Checks: w.checks}
	var list []Happening
	for i, e := range w.scenario.Events {
		if w.fired[i] || e.Turn > w.steps || e.At > w.elapsed || e.When != nil && !e.When(now) {
			continue
		}
		w.fired[i] = true
		list = append(list, e)
	}
	return list
}

// schedule lets events happen in order without holding up the clock.
func (w *scenarioWorld) schedule(list []Happening) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.queue = append(w.queue, list...)
	if w.busy || len(w.queue) == 0 {
		return
	}
	w.busy = true
	w.work.Go(func() {
		for {
			w.mu.Lock()
			if len(w.queue) == 0 {
				w.busy = false
				w.mu.Unlock()
				return
			}
			e := w.queue[0]
			w.queue = w.queue[1:]
			w.mu.Unlock()
			if err := w.happen(e); err != nil && w.attempt.Err() == nil {
				w.mu.Lock()
				w.err = errors.Join(w.err, err)
				w.mu.Unlock()
			}
		}
	})
}

// probe samples every check. A probe that takes longer than a tick counts as
// failed for each tick it is late.
func (w *scenarioWorld) probe(wait bool) {
	var wg sync.WaitGroup
	for _, c := range w.scenario.Checks {
		w.mu.Lock()
		late := w.probing[c.Name]
		w.probing[c.Name] = true
		at := w.elapsed
		w.mu.Unlock()
		if late {
			w.sample(c.Name, errors.New("no answer in time"), at)
			continue
		}
		run := func() {
			ctx, cancel := context.WithTimeout(w.attempt, probeTimeout)
			defer cancel()
			err := c.Probe(ctx, w.live)
			w.mu.Lock()
			w.probing[c.Name] = false
			w.mu.Unlock()
			if w.attempt.Err() == nil {
				w.sample(c.Name, err, at)
			}
		}
		if wait {
			wg.Go(run)
		} else {
			w.work.Go(run)
		}
	}
	wg.Wait()
}

func (w *scenarioWorld) sample(name string, err error, at time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	c := w.checks[name]
	failure := ""
	if err != nil {
		failure = err.Error()
	} else {
		c.Passed++
	}
	if c.Total == 0 || (failure == "") != (c.Failure == "") {
		c.Since = at
		w.scene.add(moment{kind: "check", name: name, ok: failure == "", detail: failure})
	}
	c.Total++
	c.Failure = failure
	w.checks[name] = c
}

// finish stops what agents still run and lets the sandbox continue, for the
// grader.
func (w *scenarioWorld) finish() error {
	if w.cancel == nil {
		return nil
	}
	w.cancel()
	var err error
	if w.stepped() {
		err = w.live.Thaw(context.WithoutCancel(w.ctx))
	}
	w.work.Wait()
	return err
}
