package sim

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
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

// Passing is true once a check has passed without a break for a while. With a
// slow connection it can become true later, but not without the answers.
func Passing(check string, during time.Duration) func(Progress) bool {
	return func(p Progress) bool {
		c := p.Checks[check]
		return c.Total > 0 && c.Failure == "" && c.Last-c.Since >= during
	}
}

// Check requests a page from a web server in the sandbox after every turn or
// tick, from outside. With the [WallClock] the requests are made by the clock
// of the VM. What the server does decides the result. So does a VM that is too
// busy to ask, but not the connection between it and this program.
type Check struct {
	Name string
	Port int // has to be in Network.Open
	// Path returns the path of the next request, such as "/". With the
	// [WallClock] it is called for all of them before play begins.
	Path func() string
	// Judge returns an error if the answer to a path is wrong. It gets the first
	// 64 KB of the body. The default wants the status 200.
	Judge func(path string, page sandbox.Page) error
	// Limit is how long the server may take, measured on the VM. The default
	// is 2 seconds.
	Limit time.Duration

	// Probe is for what a request cannot tell, instead of Port and Path. An
	// error means it failed. It runs in this program, so the [WallClock],
	// which would count the time on the way, does not allow it.
	Probe Do
}

func (c Check) judge(path string, a sandbox.Answer) error {
	switch {
	case a.Err != nil:
		return a.Err
	case c.Judge != nil:
		return c.Judge(path, a.Page)
	case a.Page.Status != http.StatusOK:
		return fmt.Errorf("status %d", a.Page.Status)
	}
	return nil
}

// CheckRecord sums up a check.
type CheckRecord struct {
	Passed  int           `json:"passed"`
	Total   int           `json:"total"`
	Failure string        `json:"failure,omitempty"` // of the last sample
	Since   time.Duration `json:"since_ns"`          // when it last changed
	Last    time.Duration `json:"last_ns"`           // when the last sample was taken
	// LeftOut counts samples that are not in Total, because the connection to
	// the VM did not bring them.
	LeftOut int `json:"left_out,omitempty"`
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

// Always is a [Check] Path that stays the same.
func Always(path string) func() string { return func() string { return path } }

// Harness is an agent that runs a harness declared in the sandbox: "codex",
// "claude-code", or the Name of your own. It works on its own until it is done,
// so it takes one turn. A [Dynamic] scenario needs the [WallClock] for it, and
// goes on when it has finished. It is not started again.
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
	h.world.mu.Lock()
	_, finished := h.world.harnesses[h.name]
	h.world.mu.Unlock()
	if finished { // a Dynamic scenario goes on without it
		<-ctx.Done()
		return nil, ctx.Err()
	}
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

const (
	probeTimeout = 2 * time.Second
	// answerWait is how long an attempt waits for answers that a stalled
	// connection holds up.
	answerWait = 30 * time.Second
	// maxLeftOut is the share of a check's samples that may be missing. It is
	// also how far an uptime can be from the true one.
	maxLeftOut = 0.05
	maxSamples = 100_000
)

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
		if c.Name == "" || (c.Probe == nil) == (c.Path == nil) || seen[c.Name] {
			fail("check %q needs a name of its own, and Port and Path or else a Probe", c.Name)
		}
		seen[c.Name] = true
		wall := dynamic && d.withDefaults().Clock == (WallClock{})
		if c.Probe != nil && wall {
			fail("check %q: a Probe runs from this computer, and the WallClock would count the time on the way; use Port and Path", c.Name)
		}
		if c.Path != nil && s.Sandbox != nil && !slices.Contains(s.Sandbox.OpenPorts(), c.Port) {
			fail("check %q: port %d is not in Network.Open", c.Name, c.Port)
		}
		if c.Path != nil && wall && d.validate() == nil && d.ticks() > maxSamples {
			fail("check %q would be made %d times, and %d is the most", c.Name, d.ticks(), maxSamples)
		}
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
		w := &scenarioWorld{ctx: ctx, live: live, fresh: i == 0, film: f, harnesses: map[string]sandbox.HarnessResult{}, unwatch: func() {}}
		w.scene.asked, w.scene.stage = time.Now(), "sandbox"
		f.ready()
		sim := s.simulation(w)
		var outcome json.RawMessage // with the answers that came after play
		sim.Grader = GradeFunc(func(r Record) (Grade, error) {
			err := w.finish()
			f.end()
			if err == nil {
				err = w.collect(r.Steps)
			}
			if err == nil {
				outcome, err = canonical(w.status().Outcome)
			}
			if err != nil {
				return Grade{}, err
			}
			r.Outcome = outcome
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
		w.unwatch()
		for _, x := range w.watched {
			<-x.done
		}
		if one == nil {
			return result, err
		}
		a := one.Attempts[0]
		a.Number, a.Recording = i+1, recording
		if outcome != nil {
			a.Outcome = outcome
		}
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
	harnesses map[string]sandbox.HarnessResult
	queue     []Happening // for the goroutine that makes things happen
	busy      bool
	err       error
	left      map[string]bool
	scene     scene
	film      *film

	unwatch context.CancelFunc
	watched []*watched
}

// watched is a check that the VM makes by its own clock.
type watched struct {
	check   Check
	paths   []string
	answers <-chan sandbox.Answer
	seen    int // answers that were counted or left out, in order
	done    chan struct{}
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
	w.screens, w.checks, w.left = map[string]*Screen{}, map[string]CheckRecord{}, map[string]bool{}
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
	if err := w.watch(); err != nil {
		return Status{}, err
	}
	w.scene.began = time.Now()
	for _, x := range w.watched {
		go w.follow(x)
	}
	w.film.start(w.ctx, w.live)
	return w.status(), nil
}

// watch starts the checks of a scenario whose clock does not wait for them.
func (w *scenarioWorld) watch() error {
	d, _ := w.scenario.Mode.(Dynamic)
	if w.turnBased() || w.stepped() {
		return nil
	}
	// Answers can come after play, so ending that does not end this.
	ctx, stop := context.WithCancel(w.ctx)
	w.unwatch = stop
	var all []*watched
	for _, c := range w.scenario.Checks {
		x := &watched{check: c, done: make(chan struct{})}
		for range d.ticks() {
			x.paths = append(x.paths, c.Path())
		}
		var err error
		x.answers, err = w.live.Watch(ctx, sandbox.Watch{Port: c.Port, Paths: x.paths, Every: d.interval(), Limit: cmp.Or(c.Limit, probeTimeout)})
		if err != nil {
			return fmt.Errorf("check %q: %w", c.Name, err)
		}
		all = append(all, x)
	}
	w.watched = all
	return nil
}

// follow counts the answers in the order of the requests.
func (w *scenarioWorld) follow(x *watched) {
	defer close(x.done)
	d, _ := w.scenario.Mode.(Dynamic)
	early := map[int]sandbox.Answer{}
	for a := range x.answers {
		early[a.N] = a
		for {
			next, ok := early[x.seen]
			if !ok {
				break
			}
			delete(early, x.seen)
			if at := time.Duration(x.seen+1) * d.interval(); next.Err != nil && !errors.Is(next.Err, sandbox.ErrNoAnswer) {
				w.leaveOut(x.check.Name, 1)
			} else {
				w.sample(x.check.Name, x.check.judge(x.paths[x.seen], next), at)
			}
			x.seen++
		}
	}
}

func (w *scenarioWorld) leaveOut(name string, n int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	c := w.checks[name]
	c.LeftOut += n
	w.checks[name] = c
}

// collect waits for the answers that are still on their way after play. An
// attempt with too many missing says nothing about the agent.
func (w *scenarioWorld) collect(steps int) error {
	timeout := time.After(answerWait)
	for _, x := range w.watched {
		select {
		case <-x.done:
		case <-timeout:
			w.unwatch()
			<-x.done
			timeout = time.After(0)
		}
		w.leaveOut(x.check.Name, max(0, steps-x.seen))
		w.mu.Lock()
		missing := w.checks[x.check.Name].LeftOut
		w.mu.Unlock()
		if float64(missing) > maxLeftOut*float64(steps) {
			return fmt.Errorf("check %q: the connection to the VM did not bring %d of %d answers", x.check.Name, missing, steps)
		}
	}
	return w.ctx.Err()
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
		err = errors.Join(err, w.probe())
	} else {
		w.schedule(w.due())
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

// probe samples every check while the clock waits.
func (w *scenarioWorld) probe() error {
	var wg sync.WaitGroup
	errs := make([]error, len(w.scenario.Checks))
	for i, c := range w.scenario.Checks {
		wg.Go(func() {
			if c.Probe != nil {
				ctx, cancel := context.WithTimeout(w.attempt, probeTimeout)
				defer cancel()
				if err := c.Probe(ctx, w.live); w.attempt.Err() == nil {
					w.sample(c.Name, err, w.elapsed)
				}
				return
			}
			ctx, cancel := context.WithTimeout(w.attempt, answerWait)
			defer cancel()
			path := c.Path()
			answers, err := w.live.Watch(ctx, sandbox.Watch{Port: c.Port, Paths: []string{path}, Limit: cmp.Or(c.Limit, probeTimeout)})
			if err == nil {
				a, ok := <-answers
				if ok && (a.Err == nil || errors.Is(a.Err, sandbox.ErrNoAnswer)) {
					w.sample(c.Name, c.judge(path, a), w.elapsed)
					return
				}
				err = errors.New("the connection to the VM did not bring the answer")
			}
			errs[i] = fmt.Errorf("check %q: %w", c.Name, err)
		})
	}
	wg.Wait()
	return errors.Join(errs...)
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
		m := moment{at: time.Now(), kind: "check", name: name, ok: failure == "", detail: failure}
		if w.watched != nil { // the answer took its time to get here
			m.at = w.scene.began.Add(at)
		}
		w.scene.moments = append(w.scene.moments, m)
	}
	c.Total++
	c.Failure, c.Last = failure, at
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
