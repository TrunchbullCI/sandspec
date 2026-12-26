package harness

import (
	"fmt"
	"strings"
	"testing"
	"testing/fstest"
)

var job = Job{
	Home: "/home/ops", Dir: "/srv", Context: "be brief", Goal: "fix it", Model: "m", Proxy: "http://10.77.0.1:8100", Program: "/opt/x",
	Skills: fstest.MapFS{"deploy/SKILL.md": {Data: []byte("---\nname: deploy\n---\n")}},
	MCP:    []MCPServer{{Name: "docs", Command: []string{"docs-mcp", "-v"}, Env: map[string]string{"A": "b"}}},
}

func paths(c Config) string {
	var p []string
	for _, f := range c.Files {
		p = append(p, f.Path)
	}
	return strings.Join(p, " ")
}

func TestConfigure(t *testing.T) {
	c, err := ClaudeCode{Version: "2.1.358"}.Configure(job)
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(c); got != "/etc/claude-code/CLAUDE.md /etc/claude-code/mcp.json /home/ops/.claude/skills/deploy/SKILL.md" {
		t.Errorf("Claude Code files: %s", got)
	}
	if c.Env["ANTHROPIC_BASE_URL"] != job.Proxy || c.Env["ANTHROPIC_API_KEY"] != Placeholder {
		t.Errorf("Claude Code environment: %v", c.Env)
	}
	other := job
	other.Model, other.OtherModels = "claude-sonnet-5-6", []string{"claude-haiku-4-5"}
	c, err = ClaudeCode{}.Configure(other)
	if e := c.Env; err != nil || e["ANTHROPIC_DEFAULT_HAIKU_MODEL"] != "claude-haiku-4-5" || e["ANTHROPIC_DEFAULT_OPUS_MODEL"] != other.Model || e["ANTHROPIC_DEFAULT_SONNET_MODEL"] != other.Model {
		t.Errorf("Claude Code's families: %v, %v", c.Env, err)
	}
	c, err = Codex{Version: "0.180.0"}.Configure(job)
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(c); got != "/home/ops/.codex/config.toml /home/ops/.codex/AGENTS.md /home/ops/.agents/skills/deploy/SKILL.md" {
		t.Errorf("Codex files: %s", got)
	}
	for _, want := range []string{"base_url = \"http://10.77.0.1:8100/v1\"", "[mcp_servers.docs]\ncommand = \"docs-mcp\"\nargs = [\"-v\"]", "model = \"m\""} {
		if !strings.Contains(string(c.Files[0].Data), want) {
			t.Errorf("Codex settings lack %q:\n%s", want, c.Files[0].Data)
		}
	}
}

func TestPiProviders(t *testing.T) {
	j := job
	j.Tools = []string{"bash", "read"}
	for model, want := range map[string][3]string{
		"anthropic/claude-sonnet-5-6":            {`{"providers":{"anthropic":{"baseUrl":"http://10.77.0.1:8100"}}}`, "https://api.anthropic.com", "ANTHROPIC_API_KEY"},
		"openai/gpt-6.2-sol:high":                {`{"providers":{"openai":{"baseUrl":"http://10.77.0.1:8100/v1"}}}`, "https://api.openai.com", "OPENAI_API_KEY"},
		"openrouter/z-ai/glm-5":                  {`{"providers":{"openrouter":{"baseUrl":"http://10.77.0.1:8100/api/v1"}}}`, "https://openrouter.ai", "OPENROUTER_API_KEY"},
		"openrouter/anthropic/claude-sonnet-5.6": {`{"providers":{"openrouter":{"baseUrl":"http://10.77.0.1:8100/api"}}}`, "https://openrouter.ai", "OPENROUTER_API_KEY"},
	} {
		j.Model = model
		c, err := Pi{Version: "1.12.0"}.Configure(j)
		if err != nil {
			t.Fatal(err)
		}
		p, err := Pi{}.Provider(model)
		if err != nil || p.Upstream != want[1] || string(c.Files[0].Data) != want[0] || c.Env[want[2]] != Placeholder {
			t.Errorf("%s: %+v, %s, %v, %v", model, p, c.Files[0].Data, c.Env, err)
		}
		if got := strings.Join(c.Args, " "); got != "/opt/x --mode json --no-session --model "+model+" --tools bash,read,mcp__docs__*" {
			t.Errorf("%s: %s", model, got)
		}
		if got := paths(c); got != "/home/ops/.pi/agent/models.json /home/ops/.pi/agent/mcp.json /home/ops/.pi/agent/AGENTS.md /home/ops/.pi/agent/skills/deploy/SKILL.md" {
			t.Errorf("Pi files: %s", got)
		}
	}
	for _, model := range []string{"", "claude-sonnet-5-6", "openai/", "mistral/x"} {
		if _, err := (Pi{}).Provider(model); err == nil {
			t.Errorf("the model %q was accepted", model)
		}
	}
	j.Model, j.MaxTurns = "openai/x", 3
	if _, err := (Pi{}).Configure(j); err == nil {
		t.Error("a turn limit was accepted")
	}
}

func TestModelInRequests(t *testing.T) {
	for _, c := range []struct {
		agent       Agent
		model, want string
	}{
		{ClaudeCode{}, "claude-sonnet-5-6[1m]", "claude-sonnet-5-6"},
		{Codex{}, "gpt-6.2-sol", "gpt-6.2-sol"},
		{Pi{}, "openai/gpt-6.2-sol:high", "gpt-6.2-sol"},
		{Pi{}, "openrouter/z-ai/glm-5", "z-ai/glm-5"},
		{Pi{}, "openrouter/z-ai/glm-5:free", "z-ai/glm-5:free"},
	} {
		if p, err := c.agent.Provider(c.model); err != nil || p.Model != c.want {
			t.Errorf("%s: %q, %v", c.model, p.Model, err)
		}
	}
	for _, model := range []string{"", "sonnet", "opus[1m]", "opusplan"} {
		if _, err := (ClaudeCode{}).Provider(model); err == nil {
			t.Errorf("the model %q was accepted", model)
		}
	}
}

func TestPiSummary(t *testing.T) {
	const work = `{"type":"message_end","message":{"role":"assistant","content":[{"type":"toolCall"}],"stopReason":"toolUse","usage":{"input":10,"output":2,"cacheRead":5,"cacheWrite":3,"cost":{"total":0.1}}}}
`
	const last = `{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"done"}],"stopReason":"stop","usage":{"input":1,"output":1,"cost":{"total":0.2}}}}
`
	const settled = `{"type":"agent_settled","aborted":false}
`
	s := Pi{}.Summary([]byte(`{"type":"message_end","message":{"role":"user","content":"fix it"}}` + "\n" + work + last + settled))
	if !s.Done || s.Text != "done" || s.Error != "" || s.Turns != 2 || s.InputTokens != 19 || s.OutputTokens != 3 || s.CostUSD < 0.29 {
		t.Errorf("done: %+v", s)
	}
	for text, want := range map[string]string{
		"":             "it ended without a result",
		work:           "it stopped early: toolUse",
		work + settled: "it stopped early: toolUse",
		work + `{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"error","errorMessage":"no"}}` + "\n" + settled: "no",
	} {
		if s := (Pi{}).Summary([]byte(text)); s.Done || s.Error != want {
			t.Errorf("%q: %+v", text, s)
		}
	}
}

func TestSummary(t *testing.T) {
	s := ClaudeCode{}.Summary([]byte(`{"type":"system"}
{"type":"result","subtype":"success","is_error":false,"result":"done","num_turns":3,"total_cost_usd":0.12,"usage":{"input_tokens":10,"cache_read_input_tokens":5,"output_tokens":7}}
`))
	if !s.Done || s.Text != "done" || s.Turns != 3 || s.InputTokens != 15 || s.OutputTokens != 7 || s.CostUSD != 0.12 {
		t.Errorf("Claude Code: %+v", s)
	}
	s = Codex{}.Summary([]byte(`{"type":"item.completed","item":{"type":"agent_message","text":"done"}}
{"type":"turn.completed","usage":{"input_tokens":4,"output_tokens":2}}
`))
	if !s.Done || s.Text != "done" || s.InputTokens != 4 {
		t.Errorf("Codex: %+v", s)
	}
	if s := (Codex{}).Summary([]byte("{\"type\":\"turn.failed\",\"error\":{\"message\":\"no\"}}\n")); s.Done || s.Error != "no" {
		t.Errorf("Codex failure: %+v", s)
	}
}

func TestKeyStaysOutOfLogs(t *testing.T) {
	k := KeyValue("sk-secret")
	if text := fmt.Sprintf("%v %+v %#v %s", k, k, k, struct{ K Key }{k}); strings.Contains(text, "sk-secret") {
		t.Fatal(text)
	}
}
