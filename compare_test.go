package sim_test

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	sim "github.com/TrunchbullCI/sandspec"
	"github.com/TrunchbullCI/sandspec/harness"
	"github.com/TrunchbullCI/sandspec/host"
	"github.com/TrunchbullCI/sandspec/sandbox"
)

func seat(items ...sandbox.Item) sim.Scenario {
	return sim.Scenario{
		Name: "seat", Mode: sim.TurnBased{MaxSteps: 1}, Goal: "Repair it.",
		Sandbox:      sandbox.New("ubuntu:24.04", sandbox.Name("seat"), sandbox.User{Name: "ops", Agent: true}, sandbox.Items(items)),
		Participants: []sim.Participant{{Name: "operator", User: "ops", Agent: sim.Harness("claude-code"), Instructions: "Be quick."}},
		Grader:       func(context.Context, *sandbox.Live, sim.Record) (sim.Grade, error) { return sim.Grade{}, nil },
	}
}

func declared(change ...func(*sandbox.Harness)) sandbox.Harness {
	h := sandbox.Harness{
		Agent: harness.ClaudeCode{Version: "2.1.358"}, Model: "claude-sonnet-5-6", OtherModels: []string{"claude-haiku-4-5"},
		User: "ops", Dir: "/srv", Context: "You are on call.", MaxRequests: 7, Timeout: time.Minute, Key: harness.KeyValue("declared"),
	}
	for _, f := range change {
		f(&h)
	}
	return h
}

func launched(agent harness.Agent, model string) sim.Contender {
	return sim.Contender{Harness: sandbox.Harness{Agent: agent, Model: model}}
}

func TestWithLaunchesAnotherAgent(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "from the environment")
	s, err := seat(declared()).With("", launched(harness.Codex{Version: "1.2.3"}, "gpt-6.2-sol"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Validate(); err != nil {
		t.Error(err)
	}
	if got := s.Sandbox.Harnesses(); !slices.Equal(got, []string{"codex"}) {
		t.Errorf("harnesses %q", got)
	}
	h, _ := s.Sandbox.Harness("codex")
	if h.User != "ops" || h.Dir != "/srv" || h.Context != "You are on call." || h.MaxRequests != 7 || h.Timeout != time.Minute {
		t.Errorf("the seat's settings are gone: %+v", h)
	}
	if key, err := h.Key.Read(); key != "from the environment" || err != nil || h.OtherModels != nil {
		t.Errorf("another provider got what was declared for the first: %v %v", err, h.OtherModels)
	}
}

func TestWithKeepsWhatFitsTheSameProvider(t *testing.T) {
	s, err := seat(declared(func(h *sandbox.Harness) { h.Tools = []string{"Bash"}; h.Upstream = "https://gateway.example.com" })).
		With("operator", launched(harness.ClaudeCode{Version: "2.1.358"}, "claude-opus-5-6"))
	if err != nil {
		t.Fatal(err)
	}
	h, _ := s.Sandbox.Harness("claude-code")
	if key, _ := h.Key.Read(); key != "declared" || h.Model != "claude-opus-5-6" || h.Upstream == "" || len(h.Tools) != 1 || len(h.OtherModels) != 1 {
		t.Errorf("%+v", h)
	}
}

// Pi speaks to several providers. The key of one must not go to another.
func TestWithDoesNotSendAKeyToAnotherProvider(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "openrouter")
	box := declared(func(h *sandbox.Harness) {
		h.Agent, h.Model, h.OtherModels = harness.Pi{Version: "1.12.0"}, "anthropic/claude-sonnet-5-6", nil
	})
	s := seat(box)
	s.Participants[0].Agent = sim.Harness("pi")
	s, err := s.With("", launched(harness.Pi{Version: "1.12.0"}, "openrouter/z-ai/glm-5"))
	if err != nil {
		t.Fatal(err)
	}
	h, _ := s.Sandbox.Harness("pi")
	if key, err := h.Key.Read(); key != "openrouter" {
		t.Errorf("wrong key, %v", err)
	}
}

func TestWithRefuses(t *testing.T) {
	codex := launched(harness.Codex{Version: "1.2.3"}, "gpt-6.2-sol")
	two := seat(declared(), sandbox.User{Name: "dev", Agent: true})
	two.Participants = append(two.Participants, sim.Participant{Name: "developer", User: "dev", Agent: sim.Harness("claude-code")})
	for name, c := range map[string]struct {
		s    sim.Scenario
		c    sim.Contender
		want string
	}{
		"tools of another program": {seat(declared(func(h *sandbox.Harness) { h.Tools = []string{"Bash"} })), codex, "Tools of the declared claude-code do not fit"},
		"rules of another program": {seat(declared(func(h *sandbox.Harness) { h.Rules = []sandbox.ProxyRule{sandbox.Deny("/v1/files")} })), codex, "Rules of the declared"},
		"address of another one":   {seat(declared(func(h *sandbox.Harness) { h.Upstream = "https://gateway.example.com" })), codex, "Upstream and Key"},
		"nobody":                   {seat(declared()), sim.Contender{}, "needs a Harness or an Agent"},
		"which seat":               {two, codex, "name the participant"},
		"an alias":                 {seat(declared()), launched(harness.ClaudeCode{Version: "2.1.358"}, "opus"), "full name"},
	} {
		if _, err := c.s.With("", c.c); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := two.With("operator", codex); err == nil || !strings.Contains(err.Error(), "uses the harness") {
		t.Errorf("a shared harness: %v", err)
	}
}

func TestScenarioNeedsAGoalForAHarness(t *testing.T) {
	s := seat(declared())
	s.Goal, s.Participants[0].Instructions = "", ""
	if err := s.Validate(); err == nil || !strings.Contains(err.Error(), "Goal is required") {
		t.Errorf("%v", err)
	}
	s = seat(declared(func(h *sandbox.Harness) { h.Goal = "Written the old way." }))
	s.Goal = ""
	if err := s.Validate(); err != nil {
		t.Error(err)
	}
}

// rack is a provider of VMs that nothing can connect to.
type rack struct {
	mu        sync.Mutex
	up, most  int
	created   []string
	destroyed []string
	broken    string // the VM that cannot be removed
}

type lostVM struct{}

func (lostVM) Connect(context.Context) (io.ReadWriteCloser, error) {
	return nil, errors.New("no answer")
}
func (lostVM) String() string { return "lost" }

func (r *rack) Name() string { return "rack" }
func (r *rack) Create(_ context.Context, name string, _ time.Duration, _ func(string)) (host.VM, error) {
	r.mu.Lock()
	r.created = append(r.created, name)
	r.up++
	r.most = max(r.most, r.up)
	r.mu.Unlock()
	time.Sleep(20 * time.Millisecond)
	return lostVM{}, nil
}
func (r *rack) Find(context.Context, string) (host.VM, error) { return lostVM{}, nil }
func (r *rack) List(context.Context) ([]host.Entry, error)    { return nil, nil }
func (r *rack) Clean(context.Context) error                   { return nil }
func (r *rack) Destroy(_ context.Context, name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.destroyed = append(r.destroyed, name)
	r.up--
	if strings.HasSuffix(name, r.broken) && r.broken != "" {
		return errors.New("still there")
	}
	return nil
}

func scripts() []sim.Contender {
	idle := sim.Script(func() func(sim.Screen) (sim.Command, error) {
		return func(sim.Screen) (sim.Command, error) { return sim.Command{Done: true}, nil }
	})
	return []sim.Contender{{Name: "one", Agent: idle}, {Name: "two", Agent: idle}}
}

func TestCompareUsesANewVMForEachAttempt(t *testing.T) {
	r := &rack{broken: "-2-3"}
	s := seat(declared(func(h *sandbox.Harness) { h.Key = harness.KeyFromEnv("NOT_SET_ANYWHERE") }))
	finished := 0
	got, err := s.Compare(t.Context(), r, scripts(), sim.CompareOptions{
		Attempts: 3, Parallel: 2, Seed: 5, Finished: func(string, sim.Attempt) { finished++ },
	})
	if err == nil || !strings.Contains(err.Error(), "remove the VM") || !strings.Contains(err.Error(), "no answer") {
		t.Errorf("error %v", err)
	}
	slices.Sort(r.created)
	slices.Sort(r.destroyed)
	if len(slices.Compact(slices.Clone(r.created))) != 6 || !slices.Equal(r.created, r.destroyed) || r.most != 2 || finished != 6 {
		t.Errorf("created %q, destroyed %q, %d at a time, %d finished", r.created, r.destroyed, r.most, finished)
	}
	for _, standing := range got.Standings {
		for i, a := range standing.Attempts {
			if a.Number != i+1 || a.Seed != uint64(5+i) || a.Err == nil {
				t.Errorf("%s: %+v", standing.Name, a)
			}
		}
		if graded, passed := standing.Graded(); len(standing.Attempts) != 3 || graded != 0 || passed != 0 {
			t.Errorf("%s: %d attempts, %d graded, %d passed", standing.Name, len(standing.Attempts), graded, passed)
		}
	}
}

func TestCompareStops(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	r := &rack{}
	got, err := seat(declared()).Compare(ctx, r, scripts(), sim.CompareOptions{
		Attempts: 50, Finished: func(string, sim.Attempt) { cancel() },
	})
	if !errors.Is(err, context.Canceled) || got == nil || len(r.created) > 3 || len(r.created) != len(r.destroyed) {
		t.Errorf("%v, created %d, destroyed %d", err, len(r.created), len(r.destroyed))
	}
}

func TestCompareRefusesBeforeItCostsAnything(t *testing.T) {
	r := &rack{}
	same := scripts()
	same[1].Name = "one"
	odd := scripts()
	odd[0].Name = "../x"
	for want, c := range map[string][]sim.Contender{
		"used twice": same, "lowercase": odd, "nobody": nil,
		"NOT_SET_ANYWHERE": {{Agent: sim.Harness("claude-code")}},
	} {
		s := seat(declared(func(h *sandbox.Harness) { h.Key = harness.KeyFromEnv("NOT_SET_ANYWHERE") }))
		if _, err := s.Compare(t.Context(), r, c, sim.CompareOptions{}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
	if _, err := seat(declared()).Compare(t.Context(), host.SSH{Target: "x", Throwaway: true}, scripts(), sim.CompareOptions{}); err == nil || !strings.Contains(err.Error(), "single machine") {
		t.Errorf("one machine for all: %v", err)
	}
	if len(r.created) > 0 {
		t.Errorf("created %q", r.created)
	}
}
