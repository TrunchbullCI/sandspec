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
