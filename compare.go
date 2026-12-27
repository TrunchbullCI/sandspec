package sim

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/TrunchbullCI/sandspec/harness"
	"github.com/TrunchbullCI/sandspec/host"
	"github.com/TrunchbullCI/sandspec/sandbox"
)

// Contender is an agent that takes a seat in a scenario when it is launched.
type Contender struct {
	// Name is unique in a comparison: lowercase letters, digits and dashes.
	// It is made from the harness and its model when empty.
	Name string
	// Harness needs an Agent and a Model. It works as the seat's User, on the
	// scenario's Goal. Dir, Context, Skills, MCP, MaxTurns, MaxRequests and
	// Timeout come from the harness that the sandbox declares for the seat,
	// unless they are set here. So do the settings that only make sense for
	// one program or provider, if it is the same one. Key defaults to the
	// provider's usual variable, such as ANTHROPIC_API_KEY.
	Harness sandbox.Harness
	// Agent is used instead of Harness when set: a [Model], a [Script], or a
	// [Harness] that the sandbox declares.
	Agent Agent
}

var contenderRE = regexp.MustCompile("^[a-z0-9]+(-[a-z0-9]+)*$")
var notInName = regexp.MustCompile("[^a-z0-9]+")

// seat finds a participant, or returns -1.
func (s Scenario) seat(participant string) int {
	if participant == "" && len(s.Participants) == 1 {
		return 0
	}
	return slices.IndexFunc(s.Participants, func(p Participant) bool { return p.Name == participant })
}

// With returns the scenario with another agent in a seat. The participant may
// be empty when there is only one.
func (s Scenario) With(participant string, c Contender) (Scenario, error) {
	wrong := func(format string, args ...any) (Scenario, error) {
		return s, fmt.Errorf("scenario %q: "+format, append([]any{s.Name}, args...)...)
	}
	if s.Sandbox == nil {
		return wrong("Sandbox is required")
	}
	seat := s.seat(participant)
	if seat < 0 {
		var names []string
		for _, p := range s.Participants {
			names = append(names, p.Name)
		}
		return wrong("name the participant to replace, one of %q", names)
	}
	s.Participants = slices.Clone(s.Participants)
	p := &s.Participants[seat]
	before, _ := p.Agent.(Harness)
	declared, _ := s.Sandbox.Harness(string(before))
	name := ""
	switch chosen, isHarness := c.Agent.(Harness); {
	case isHarness:
		name = string(chosen)
	case c.Agent == nil && c.Harness.Agent == nil:
		return wrong("a Contender needs a Harness or an Agent")
	case c.Agent == nil:
		name = c.Harness.Agent.Name()
	}
	for i, other := range s.Participants {
		if h, ok := other.Agent.(Harness); ok && i != seat && (string(h) == name || h == before) {
			return wrong("participant %q uses the harness %q too", other.Name, string(h))
		}
	}
	if string(before) != name {
		s.Sandbox = s.Sandbox.Without(string(before))
	}
	if c.Agent != nil {
		p.Agent = c.Agent
		return s, nil
	}
	if same, ok := s.Sandbox.Harness(name); ok {
		declared = same
		s.Sandbox = s.Sandbox.Without(name)
	}
	h, err := launch(c.Harness, declared)
	if err != nil {
		return wrong("%w", err)
	}
	h.User = p.User
	s.Sandbox = s.Sandbox.With(h)
	p.Agent = Harness(name)
	return s, nil
}

// launch fills in a harness from the one that was declared for its seat.
func launch(h, declared sandbox.Harness) (sandbox.Harness, error) {
	name := h.Agent.Name()
	to, err := h.Agent.Provider(h.Model)
	if err != nil {
		return h, fmt.Errorf("%s: %w", name, err)
	}
	if declared.Agent != nil {
		h.Dir = cmp.Or(h.Dir, declared.Dir)
		h.Context = cmp.Or(h.Context, declared.Context)
		h.Goal = cmp.Or(h.Goal, declared.Goal)
		h.MaxTurns = cmp.Or(h.MaxTurns, declared.MaxTurns)
		h.MaxRequests = cmp.Or(h.MaxRequests, declared.MaxRequests)
		h.Timeout = cmp.Or(h.Timeout, declared.Timeout)
		if h.Skills == nil {
			h.Skills = declared.Skills
		}
		if h.MCP == nil {
			h.MCP = declared.MCP
		}
		from, err := declared.Agent.Provider(declared.Model)
		program := declared.Agent.Name() == name
		provider := program && err == nil && from.Upstream == to.Upstream
		// Limits must not get lost without a word.
		lost := func(what string) (sandbox.Harness, error) {
			return h, fmt.Errorf("the %s of the declared %s do not fit %s with %s; declare %s in the sandbox with its own", what, declared.Agent.Name(), name, h.Model, name)
		}
		if h.Tools == nil && len(declared.Tools) > 0 {
			if !program {
				return lost("Tools")
			}
			h.Tools = declared.Tools
		}
		if h.Rules == nil && len(declared.Rules) > 0 {
			if !provider {
				return lost("Rules")
			}
			h.Rules = declared.Rules
		}
		if h.Upstream == "" && declared.Upstream != "" {
			if !provider {
				return lost("Upstream and Key")
			}
			h.Upstream = declared.Upstream
		}
		if provider && h.OtherModels == nil {
			h.OtherModels = declared.OtherModels
		}
		if provider && h.Key.IsZero() {
			h.Key = declared.Key
		}
	}
	if h.Key.IsZero() && to.KeyEnv != "" {
		h.Key = harness.KeyFromEnv(to.KeyEnv)
	}
	return h, nil
}

func (c Contender) name(s Scenario) string {
	h := c.Harness
	if declared, ok := c.Agent.(Harness); ok && s.Sandbox != nil {
		h, _ = s.Sandbox.Harness(string(declared))
	} else if m, ok := c.Agent.(Model); ok {
		h.Model = m.Name
	}
	name := h.Model
	if h.Agent != nil {
		name = h.Agent.Name() + "-" + name
	}
	return cmp.Or(c.Name, strings.Trim(notInName.ReplaceAllString(strings.ToLower(name), "-"), "-"))
}

// CompareOptions are the choices of one comparison.
type CompareOptions struct {
	// Participant is the seat that the contenders take. It may be empty when
	// the scenario has only one.
	Participant string
	Attempts    int // of each contender; 1 by default
	Parallel    int // attempts at a time, each on its own VM; 1 by default
	// Seed is the seed of everyone's first attempt. Attempt n uses Seed+n-1.
	Seed uint64
	// TTL is how long each VM may live. The default is one hour.
	TTL time.Duration
	// Out is a new folder for the results, described in RESULTS.md. Nothing
	// is written without it.
	Out string
	// Progress receives a line for every step.
	Progress func(string)
	// Finished receives every attempt when it is over, one at a time.
	Finished func(contender string, a Attempt)
}

// Comparison holds the attempts of every contender, in the order given.
type Comparison struct {
	Simulation string     `json:"simulation"`
	Standings  []Standing `json:"standings"`
}

// Standing is how one contender did.
type Standing struct {
	Name string `json:"name"`
	// Attempts are sorted by number. One with an Err says nothing about the
	// contender, because the machine, an event or the grader broke.
	Attempts []Attempt `json:"attempts"`
}

// Graded counts the attempts that have a grade and those that passed.
func (s Standing) Graded() (graded, passed int) {
	for _, a := range s.Attempts {
		if a.Err == nil && a.Grade != nil {
			graded++
			if a.Grade.Pass {
				passed++
			}
		}
	}
	return graded, passed
}

// Compare plays the scenario with several agents, several times each. Every
// attempt gets a new VM, which is removed afterwards. The error is not nil if
// any attempt broke or a VM could not be removed; the result still holds what
// happened, also when ctx ended early.
func (s Scenario) Compare(ctx context.Context, on host.Provider, contenders []Contender, o CompareOptions) (*Comparison, error) {
	vms, err := host.Fresh(on)
	if err != nil {
		return nil, err
	}
	if len(contenders) == 0 {
		return nil, errors.New("there is nobody to compare")
	}
	result := &Comparison{Simulation: s.Name}
	var scenarios []Scenario
	var errs []error
	for _, c := range contenders {
		name := c.name(s)
		one, err := s.With(o.Participant, c)
		if err == nil {
			err = errors.Join(one.Validate(), one.CheckKeys())
		}
		if err == nil && !contenderRE.MatchString(name) {
			err = errors.New("a Name has lowercase letters, digits and single dashes only")
		}
		if err == nil && slices.ContainsFunc(result.Standings, func(s Standing) bool { return s.Name == name }) {
			err = errors.New("the Name is used twice")
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("contender %q: %w", name, err))
		}
		scenarios = append(scenarios, one)
		result.Standings = append(result.Standings, Standing{Name: name})
	}
	// A list shows whether the provider lets us in.
	if len(errs) == 0 {
		_, err := vms.List(ctx)
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	var out *folder
	if o.Out != "" {
		if out, err = newFolder(ctx, s, on, contenders, scenarios, result, o); err != nil {
			return nil, err
		}
	}

	var id [3]byte
	_, _ = rand.Read(id[:])
	base := s.Sandbox.Name()
	base = strings.Trim(base[:min(16, len(base))], "-") + "-" + hex.EncodeToString(id[:])
	var mu sync.Mutex
	var work sync.WaitGroup
	slots := make(chan struct{}, max(o.Parallel, 1))
	// Everyone's first attempt goes before anyone's second, so that a run
	// that is stopped early is still a fair one.
	for turn := range max(o.Attempts, 1) * len(scenarios) {
		n, i := turn/len(scenarios)+1, turn%len(scenarios)
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		work.Go(func() {
			defer func() { <-slots }()
			at := &result.Standings[i]
			label := fmt.Sprintf("%s %d", at.Name, n)
			a, err := scenarios[i].runOnNew(ctx, vms, fmt.Sprintf("%s-%d-%d", base, i+1, n), Options{Seed: o.Seed + uint64(n-1)}, sandbox.Options{
				TTL: cmp.Or(o.TTL, time.Hour), Progress: func(text string) {
					if o.Progress != nil {
						mu.Lock()
						defer mu.Unlock()
						o.Progress(label + ": " + text)
					}
				},
			})
			a.Number = n
			mu.Lock()
			defer mu.Unlock()
			at.Attempts = append(at.Attempts, a)
			var unsaved error
			if out != nil {
				unsaved = out.add(i, a)
			}
			for _, err := range []error{a.Err, err, unsaved} {
				if err != nil {
					errs = append(errs, fmt.Errorf("%s: %w", label, err))
				}
			}
			if o.Finished != nil {
				o.Finished(at.Name, a)
			}
		})
	}
	work.Wait()
	for _, at := range result.Standings {
		slices.SortFunc(at.Attempts, func(a, b Attempt) int { return a.Number - b.Number })
	}
	return result, errors.Join(append(errs, ctx.Err())...)
}

// runOnNew plays one attempt on a VM of its own. The error is about removing
// the VM; that of the attempt is in it.
func (s Scenario) runOnNew(ctx context.Context, vms host.Provider, name string, o Options, up sandbox.Options) (a Attempt, err error) {
	asked := time.Now()
	a = Attempt{Seed: o.Seed, End: EndError}
	broke := func(stage string, err error) Attempt {
		if ctx.Err() != nil {
			stage = "stopped"
		}
		a.Err, a.scene = err, &scene{asked: asked, stage: stage}
		return a
	}
	remove := func() error {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		return vms.Destroy(ctx, name)
	}
	vm, err := vms.Create(ctx, name, up.TTL, up.Progress)
	if err != nil {
		_ = remove() // there is nothing to remove, unless it was interrupted
		return broke("host", fmt.Errorf("create a VM: %w", err)), nil
	}
	defer func() {
		if err = remove(); err != nil {
			err = fmt.Errorf("remove the VM %s: %w", name, err)
		}
	}()
	r, err := s.Run(ctx, vm, o, up)
	if r == nil || len(r.Attempts) == 0 {
		return broke("sandbox", err), nil
	}
	a = r.Attempts[0]
	a.scene.asked = asked
	return a, nil
}
