package e2e

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	sim "github.com/TrunchbullCI/sandspec"
	"github.com/TrunchbullCI/sandspec/harness"
	"github.com/TrunchbullCI/sandspec/host"
	"github.com/TrunchbullCI/sandspec/sandbox"
)

// sameVM hands out the test machine again and again, where a new one for each
// attempt is not to be had. Lima makes real copies.
type sameVM struct {
	host.VM
}

func (*sameVM) Name() string { return "same" }
func (s *sameVM) Create(context.Context, string, time.Duration, func(string)) (host.VM, error) {
	return s.VM, nil
}
func (s *sameVM) Find(context.Context, string) (host.VM, error) { return s.VM, nil }
func (*sameVM) List(context.Context) ([]host.Entry, error)      { return nil, nil }
func (*sameVM) Destroy(context.Context, string) error           { return nil }
func (*sameVM) Clean(context.Context) error                     { return nil }

func script(run string) sim.Agent {
	return sim.Script(func() func(sim.Screen) (sim.Command, error) {
		ran := false
		return func(sim.Screen) (sim.Command, error) {
			if ran {
				return sim.Command{Done: true}, nil
			}
			ran = true
			return sim.Command{Run: run}, nil
		}
	})
}

// A run that is interrupted, or a machine that is lost, during grading must not
// count against the agent.
func TestNoGradeWithoutAMachine(t *testing.T) {
	for name, end := range map[string]func(context.CancelFunc, *sandbox.Live){
		"interrupted": func(cancel context.CancelFunc, _ *sandbox.Live) { cancel() },
		"lost":        func(_ context.CancelFunc, l *sandbox.Live) { _ = l.Down(context.Background()) },
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r, err := sim.Scenario{
				Name: "gone", Sandbox: desk(), Mode: sim.TurnBased{MaxSteps: 1},
				Participants: []sim.Participant{{Name: "dev", User: "dev", Agent: script("true")}},
				Grader: func(ctx context.Context, l *sandbox.Live, _ sim.Record) (sim.Grade, error) {
					end(cancel, l)
					_, err := l.Shell(ctx, "true")
					return sim.Grade{Notes: "it does not answer"}, map[bool]error{true: errors.New("the sandbox still works")}[err == nil]
				},
			}.Run(ctx, vm(t), sim.Options{}, sandbox.Options{})
			if err == nil || r == nil || r.Attempts[0].Grade != nil || r.Attempts[0].End != sim.EndError || !strings.Contains(err.Error(), "could not finish") {
				t.Errorf("%+v, %v", r, err)
			}
		})
	}
}

// Claude Code is declared, and Codex takes its seat next to two scripts.
func TestCompare(t *testing.T) {
	machine := vm(t)
	s := newStub(t, func(w http.ResponseWriter, _ int, body string) { openai(w, body, "echo fixed > state") })
	box := desk(sandbox.File{Path: "/work/state", Content: "fine\n", Owner: "dev"}, sandbox.Harness{
		Agent: harness.ClaudeCode{Version: claudeVersion}, User: "dev", Dir: "/work", Model: "claude-stub",
		Timeout: 2 * time.Minute, Key: harness.KeyFromEnv("NOT_NEEDED_BY_OTHERS"),
	})
	var kernels sync.Map
	scenario := sim.Scenario{
		Name: "broken-state", Sandbox: box, Mode: sim.TurnBased{MaxSteps: 1, ActionTimeout: 3 * time.Minute},
		Goal:         "Write fixed into the file state.",
		Participants: []sim.Participant{{Name: "dev", User: "dev", Agent: sim.Harness("claude-code"), Instructions: "Change nothing else."}},
		Events:       []sim.Happening{{Name: "a bad edit", Do: sim.Exec("echo broken > /work/state")}},
		Grader: func(ctx context.Context, l *sandbox.Live, _ sim.Record) (sim.Grade, error) {
			got, err := l.ReadFile(ctx, "/work/state")
			boot, bootErr := l.Shell(ctx, "cat /proc/sys/kernel/random/boot_id")
			kernels.Store(boot, true)
			err = errors.Join(err, bootErr)
			return sim.Grade{Pass: string(got) == "fixed\n", Notes: strings.TrimSpace(string(got))}, err
		},
	}
	var on host.Provider = &sameVM{VM: machine}
	parallel := 1
	isLima := strings.HasPrefix(os.Getenv("SIMBOX_TEST_HOST"), "lima")
	if isLima {
		on, parallel = host.Lima{}, 2
	}
	r, err := scenario.Compare(t.Context(), on, []sim.Contender{
		{Harness: sandbox.Harness{Agent: harness.Codex{Version: codexVersion}, Model: "gpt-stub", Upstream: s.url, Key: harness.KeyValue(fakeKey)}},
		{Name: "repair", Agent: script("echo fixed > /work/state")},
		{Name: "nothing", Agent: script("true")},
	}, sim.CompareOptions{Attempts: 2, Parallel: parallel, Progress: func(text string) { t.Log(text) }})
	if err != nil {
		t.Fatal(err)
	}
	different := 0
	kernels.Range(func(any, any) bool { different++; return true })
	if isLima && different != 6 {
		t.Errorf("6 attempts ran on %d VMs", different)
	}
	want := map[string]int{"codex-gpt-stub": 2, "repair": 2, "nothing": 0}
	for _, at := range r.Standings {
		graded, passed := at.Graded()
		if graded != 2 || passed != want[at.Name] {
			t.Errorf("%s: %d graded, %d passed", at.Name, graded, passed)
		}
		for _, a := range at.Attempts {
			t.Logf("%s %d: %+v", at.Name, a.Number, *a.Grade)
		}
	}
	goal := false
	for _, q := range s.all() {
		goal = goal || strings.Contains(q.body, "Write fixed into the file state.") && strings.Contains(q.body, "Change nothing else.")
	}
	if !goal {
		t.Error("the scenario's goal did not reach Codex")
	}
	if left, err := on.List(t.Context()); err != nil || len(left) > 0 {
		t.Errorf("left behind: %+v, %v", left, err)
	}
}
