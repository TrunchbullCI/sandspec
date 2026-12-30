package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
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
	s := newStub(t, func(w http.ResponseWriter, _ int, body string) {
		openai(w, body, "echo fixed > state; cat password; echo $SIMBOX_KEY")
	})
	const password = "correct-horse-battery"
	box := desk(sandbox.File{Path: "/work/state", Content: "fine\n", Owner: "dev"},
		sandbox.File{Path: "/work/password", Content: password + "\n", Owner: "dev"}, sandbox.Secret(password),
		sandbox.Proxy{Name: "shop", Users: []string{"dev"}, Rules: []sandbox.ProxyRule{sandbox.Reply("GET /", 200, "{}")}}, sandbox.Harness{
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
			return sim.Grade{Pass: string(got) == "fixed\n", Notes: strings.TrimSpace(string(got)) + " with " + password}, err
		},
	}
	out := filepath.Join(t.TempDir(), "results")
	var on host.Provider = &sameVM{VM: machine}
	parallel := 1
	isLima := strings.HasPrefix(os.Getenv("SIMBOX_TEST_HOST"), "lima")
	if isLima {
		on, parallel = host.Lima{}, 2
	}
	r, err := scenario.Compare(t.Context(), on, []sim.Contender{
		{Harness: sandbox.Harness{Agent: harness.Codex{Version: codexVersion}, Model: "gpt-stub", Upstream: s.url, Key: harness.KeyValue(fakeKey)}},
		{Name: "repair", Agent: script("echo fixed > /work/state; head -c 9 /work/password; sleep 0.3; tail -c +10 /work/password; echo $SHOP_TOKEN")},
		{Name: "nothing", Agent: script("true")},
	}, sim.CompareOptions{Out: out, Attempts: 2, Parallel: parallel, Progress: func(text string) { t.Log(text) }})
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
	checkResults(t, out, password)
	if left, err := on.List(t.Context()); err != nil || len(left) > 0 {
		t.Errorf("left behind: %+v, %v", left, err)
	}
}

// checkResults reads the folder as a stranger would.
func checkResults(t *testing.T, dir, password string) {
	t.Helper()
	type file struct {
		Path, SHA256 string
		Bytes        int
	}
	var result struct {
		Format     string
		FinishedAt *time.Time `json:"finished_at"`
		Agents     []struct{ ID, Kind string }
		Attempts   []struct {
			Agent, Status  string
			Number         int
			SetupMS        *int           `json:"setup_ms"`
			PlayMS         *int           `json:"play_ms"`
			Usage          map[string]any `json:"usage"`
			SecretsRemoved int            `json:"secrets_removed"`
			Files          map[string]*file
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, "result.json"))
	if err == nil {
		err = json.Unmarshal(data, &result)
	}
	if err != nil {
		t.Fatal(err)
	}
	if result.Format != "sandspec/results" || result.FinishedAt == nil || len(result.Agents) != 3 || len(result.Attempts) != 6 {
		t.Errorf("result.json: %s", data)
	}
	named := map[string]bool{"result.json": true}
	for _, a := range result.Attempts {
		if a.SetupMS == nil || *a.SetupMS <= 0 || a.PlayMS == nil || *a.PlayMS <= 0 {
			t.Errorf("%s %d has no times", a.Agent, a.Number)
		}
		// The grader's notes have the password. The script prints it and a
		// token too, and Codex does so in its transcript and in its output.
		want := map[string]int{"codex-gpt-stub": 5, "repair": 3, "nothing": 1}[a.Agent]
		if a.SecretsRemoved != want {
			t.Errorf("%s %d: %d secrets removed, want %d", a.Agent, a.Number, a.SecretsRemoved, want)
		}
		if isAgent := a.Agent == "codex-gpt-stub"; isAgent != (a.Usage != nil) || isAgent != (a.Files["output"] != nil) || isAgent && a.Usage["cost_usd"] != nil {
			t.Errorf("%s %d: usage %v, files %v", a.Agent, a.Number, a.Usage, a.Files)
		}
		for kind, f := range a.Files {
			if f == nil {
				continue
			}
			named[f.Path] = true
			text, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(f.Path)))
			if err != nil || fmt.Sprintf("%x", sha256.Sum256(text)) != f.SHA256 || len(text) != f.Bytes {
				t.Errorf("%s does not match its hash, %v", f.Path, err)
			}
			for line := range strings.Lines(string(text)) {
				if !json.Valid([]byte(line)) {
					t.Errorf("%s: %q", f.Path, line)
				}
			}
			if kind == "events" && !strings.Contains(string(text), `"type":"start"`) {
				t.Errorf("%s: %s", f.Path, text)
			}
			if kind == "transcript" && a.Agent == "repair" && strings.Count(string(text), "[secret removed]") < 2 {
				t.Errorf("%s: %s", f.Path, text)
			}
		}
	}
	err = filepath.WalkDir(dir, func(name string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, name)
		if !named[filepath.ToSlash(rel)] {
			t.Errorf("%s is not in result.json", rel)
		}
		text, err := os.ReadFile(name)
		for _, secret := range []string{password, fakeKey, "correct-h", "battery"} {
			if strings.Contains(string(text), secret) {
				t.Errorf("%s has %q", rel, secret)
			}
		}
		return err
	})
	if err != nil {
		t.Error(err)
	}
}
