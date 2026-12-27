package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	sim "github.com/TrunchbullCI/sandspec"
	"github.com/TrunchbullCI/sandspec/harness"
	"github.com/TrunchbullCI/sandspec/sandbox"
)

func scenario() sim.Scenario {
	return sim.Scenario{Name: "x", Sandbox: sandbox.New("ubuntu:24.04", sandbox.User{Name: "ops", Agent: true}, sandbox.Harness{
		Agent: harness.ClaudeCode{Version: "1.0.0"}, Model: "claude-sonnet-5-6", User: "ops",
	})}
}

func TestChoice(t *testing.T) {
	for text, want := range map[string]harness.Agent{
		"claude-code=claude-opus-5-6":       harness.ClaudeCode{Version: "1.0.0"}, // as declared
		"claude-code@2.0.0=claude-opus-5-6": harness.ClaudeCode{Version: "2.0.0"},
		"codex@1.2.3=gpt-6.2-sol":           harness.Codex{Version: "1.2.3"},
	} {
		c, err := choice{text: text}.contender(scenario())
		if err != nil || c.Harness.Agent != want || !strings.HasSuffix(text, "="+c.Harness.Model) {
			t.Errorf("%s: %+v, %v", text, c.Harness, err)
		}
	}
	if c, err := (choice{text: "claude-code"}).contender(scenario()); err != nil || c.Agent != sim.Harness("claude-code") {
		t.Errorf("%+v, %v", c, err)
	}
	if c, err := (choice{"fix=a=b", true}).contender(scenario()); err != nil || c.Name != "fix" || c.Agent == nil {
		t.Errorf("%+v, %v", c, err)
	}
	for _, wrong := range []choice{{"codex", false}, {"claude-code@2.0.0", false}, {"nobody=m", false}, {"true", true}} {
		if _, err := wrong.contender(scenario()); err == nil {
			t.Errorf("%+v is fine", wrong)
		}
	}
}

func TestTable(t *testing.T) {
	grade := func(score float64) *sim.Grade { return &sim.Grade{Pass: score > 0.5, Score: score} }
	used := map[string]sim.PlayerStats{"operator": {Usage: &sim.Usage{Requests: 4, InputTokens: 1000, OutputTokens: 50}}}
	paid := map[string]sandbox.HarnessResult{"claude-code": {Summary: harness.Summary{CostUSD: 0.25}}}
	var out bytes.Buffer
	(&app{out: &out}).table(&sim.Comparison{Standings: []sim.Standing{
		{Name: "claude", Attempts: []sim.Attempt{
			{Grade: grade(1), Players: used, Harnesses: paid, Duration: 2 * time.Second},
			{Grade: grade(0.5), Players: used, Harnesses: paid, Duration: 4 * time.Second},
		}},
		{Name: "codex", Attempts: []sim.Attempt{{Grade: grade(1), Players: used, Duration: time.Second}, {Err: context.Canceled}}},
		{Name: "script", Attempts: []sim.Attempt{{Err: context.Canceled}}},
	}})
	var rows []string
	for line := range strings.Lines(out.String()) {
		rows = append(rows, strings.Join(strings.Fields(line), " "))
	}
	want := []string{"", "AGENT PASSED MEAN SCORE MEAN TIME REQUESTS TOKENS IN OUT COST BROKE",
		"claude 1 of 2 0.75 3s 8 2000 100 about $0.50 0", "codex 1 of 1 1.00 1s 4 1000 50 unknown 1", "script 0 of 0 - - - - - - 1"}
	if strings.Join(rows, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s", out.String())
	}
}
