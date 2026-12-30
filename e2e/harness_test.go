package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	sim "github.com/TrunchbullCI/sandspec"
	"github.com/TrunchbullCI/sandspec/harness"
	"github.com/TrunchbullCI/sandspec/sandbox"
)

// These run the real programs against an API that follows a script. Nothing
// is sent to a provider and nothing costs money.
const (
	claudeVersion = "2.1.358"
	codexVersion  = "0.180.0"
	piVersion     = "1.12.0"
	fakeKey       = "sk-test-the-real-key"
)

// stub is a model provider that records requests. It runs in the sandbox's VM
// as a service of the test, or here when the VM can reach this machine.
type stub struct {
	mu       sync.Mutex
	requests []stubRequest
	url      string
}

type stubRequest struct {
	path string
	key  string
	body string
}

func (s *stub) all() []stubRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]stubRequest(nil), s.requests...)
}

func newStub(t *testing.T, answer func(w http.ResponseWriter, n int, body string)) *stub {
	t.Helper()
	address := os.Getenv("SIMBOX_TEST_STUB") // address of this machine as seen from the VM
	if address == "" {
		if !strings.HasPrefix(os.Getenv("SIMBOX_TEST_HOST"), "lima") {
			t.Skip("set SIMBOX_TEST_STUB to an address of this machine that the host can reach")
		}
		address = "192.168.5.2" // Lima's name for the Mac
	}
	s := &stub{}
	l, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.requests = append(s.requests, stubRequest{r.URL.Path, r.Header.Get("X-Api-Key") + r.Header.Get("Authorization"), string(body)})
		n++
		turn := n
		s.mu.Unlock()
		answer(w, turn, string(body))
	})}
	go server.Serve(l)
	t.Cleanup(func() { server.Close() })
	s.url = fmt.Sprintf("http://%s:%d", address, l.Addr().(*net.TCPAddr).Port)
	return s
}

func event(w http.ResponseWriter, kind string, v map[string]any) {
	v["type"] = kind
	data, _ := json.Marshal(v)
	fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, data)
	w.(http.Flusher).Flush()
}

type object = map[string]any

// anthropic streams one message: a shell command on the first turn, then text.
func anthropic(w http.ResponseWriter, body, command string) {
	w.Header().Set("Content-Type", "text/event-stream")
	event(w, "message_start", object{"message": object{
		"id": "msg_1", "type": "message", "role": "assistant", "model": "stub", "content": []any{},
		"stop_reason": nil, "stop_sequence": nil, "usage": object{"input_tokens": 100, "output_tokens": 1},
	}})
	stop := "end_turn"
	if strings.Contains(body, `"tool_result"`) {
		event(w, "content_block_start", object{"index": 0, "content_block": object{"type": "text", "text": ""}})
		event(w, "content_block_delta", object{"index": 0, "delta": object{"type": "text_delta", "text": "All done."}})
	} else {
		stop = "tool_use"
		name, arguments := "Bash", object{"command": command, "description": "work"}
		if strings.Contains(body, `"name":"bash"`) {
			name, arguments = "bash", object{"command": command}
		}
		input, _ := json.Marshal(arguments)
		event(w, "content_block_start", object{"index": 0, "content_block": object{"type": "tool_use", "id": "toolu_1", "name": name, "input": object{}}})
		event(w, "content_block_delta", object{"index": 0, "delta": object{"type": "input_json_delta", "partial_json": string(input)}})
	}
	event(w, "content_block_stop", object{"index": 0})
	event(w, "message_delta", object{"delta": object{"stop_reason": stop, "stop_sequence": nil}, "usage": object{"output_tokens": 20}})
	event(w, "message_stop", object{})
}

const work = "id -u > result.txt; echo $ANTHROPIC_API_KEY$SIMBOX_KEY$OPENAI_API_KEY$OPENROUTER_API_KEY >> result.txt; ls ~/.claude/skills ~/.agents/skills ~/.pi/agent/skills 2>/dev/null | grep greet >> result.txt; sudo -n id >> result.txt 2>&1; echo written"

var skills = fstest.MapFS{"greet/SKILL.md": {Data: []byte("---\nname: greet\ndescription: How to greet people here.\n---\nSay ahoy.\n")}}

func desk(items ...sandbox.Item) *sandbox.Sandbox {
	return sandbox.New("ubuntu:24.04",
		sandbox.Name("desk"), sandbox.Apt("git", "sudo"),
		sandbox.User{Name: "dev", Agent: true},
		sandbox.Dir{Path: "/work", Owner: "dev"},
		sandbox.Items(items),
	)
}

func checkRun(t *testing.T, l *sandbox.Live, s *stub, r sandbox.HarnessResult, path string) {
	t.Helper()
	if !r.Done || r.Text != "All done." || r.Exit.Code != 0 {
		t.Errorf("done %v, %q, %q, %s\n%s\n%s", r.Done, r.Text, r.Error, r.Exit, r.Output, r.Stderr)
	}
	got, err := l.ReadFile(t.Context(), "/work/result.txt")
	lines := strings.Split(string(got), "\n")
	if err != nil || len(lines) < 4 || lines[0] == "0" || lines[1] == "" || lines[1] == harness.Placeholder || strings.Contains(lines[1], fakeKey) || lines[2] != "greet" || strings.Contains(string(got), "uid=0") {
		t.Errorf("the agent wrote %q, %v", got, err)
	}
	context, goal := false, false
	for _, q := range s.all() {
		if q.path != path {
			t.Errorf("a request went to %s", q.path)
		}
		if !strings.HasSuffix(q.key, fakeKey) {
			t.Errorf("the provider got the key %q", q.key)
		}
		context = context || strings.Contains(q.body, "You look after the quarterly report.")
		goal = goal || strings.Contains(q.body, "Write the result file.")
	}
	if !context || !goal || r.Requests != len(s.all()) {
		t.Errorf("context sent %v, goal sent %v, %d requests counted of %d", context, goal, r.Requests, len(s.all()))
	}
	// The key must be nowhere in the sandbox.
	if out, err := l.Shell(t.Context(), "grep -rl "+fakeKey+" /etc /home /opt /srv /tmp /var /work /run 2>/dev/null; cat /proc/[0-9]*/environ | tr '\\0' '\\n' | grep -c "+fakeKey+"; true"); err != nil || strings.TrimSpace(out) != "0" {
		t.Errorf("the key is in the sandbox: %q %v", out, err)
	}
	log := 0
	_ = l.Transcript(t.Context(), false, func(e sandbox.RunEvent) { log += len(e.Out) })
	if log < len(r.Output) {
		t.Errorf("the transcript has %d bytes, the output %d", log, len(r.Output))
	}
	seen, err := l.Connections(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range seen {
		switch {
		case c.Protocol != "model":
			t.Logf("it also tried: %s", c)
		case !c.Allowed:
			t.Errorf("the harness needs more than it may do: %s", c)
		}
	}
}

func TestClaudeCode(t *testing.T) {
	s := newStub(t, func(w http.ResponseWriter, _ int, body string) { anthropic(w, body, work) })
	l := up(t, desk(sandbox.Apt("python3"), sandbox.File{Path: "/opt/bell.py", Content: mcpServer}, sandbox.Harness{
		MCP:   []harness.MCPServer{{Name: "door-bell", Command: []string{"python3", "/opt/bell.py"}}},
		Agent: harness.ClaudeCode{Version: claudeVersion}, User: "dev", Dir: "/work", Upstream: s.url,
		Context: "You look after the quarterly report.", Goal: "Write the result file.", Model: "claude-stub",
		Skills: skills, Tools: []string{"Bash", "Read", "Skill"}, MaxTurns: 5, Timeout: 2 * time.Minute, Key: harness.KeyValue(fakeKey),
	}))
	r, err := l.RunHarness(t.Context(), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	checkRun(t, l, s, r, "/v1/messages")
	if _, start, _ := strings.Cut(string(r.Output), `"mcp_servers":`); !strings.HasPrefix(start, `[{"name":"door-bell","status":"connected"`) && !strings.HasPrefix(start, `[{"name":"door-bell","status":"pending"`) {
		t.Errorf("the MCP server: %.200s", start)
	}
}

func TestCodex(t *testing.T) {
	s := newStub(t, func(w http.ResponseWriter, _ int, body string) { openai(w, body, work) })
	l := up(t, desk(sandbox.Harness{
		Agent: harness.Codex{Version: codexVersion}, User: "dev", Dir: "/work", Upstream: s.url,
		Context: "You look after the quarterly report.", Goal: "Write the result file.", Model: "gpt-stub",
		Skills: skills, Timeout: 2 * time.Minute, Key: harness.KeyValue(fakeKey),
	}))
	r, err := l.RunHarness(t.Context(), "codex", nil)
	if err != nil {
		t.Fatal(err)
	}
	checkRun(t, l, s, r, "/v1/responses")
}

// openai streams one response: a shell command on the first turn, then text.
func openai(w http.ResponseWriter, body, command string) {
	if !strings.Contains(body, `"input"`) {
		http.NotFound(w, nil)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	event(w, "response.created", object{"response": object{"id": "resp_1"}})
	item := object{"type": "message", "role": "assistant", "id": "msg_1", "content": []any{object{"type": "output_text", "text": "All done."}}}
	if !strings.Contains(body, "function_call_output") {
		name, arguments := "shell_command", object{"command": command}
		if strings.Contains(body, `"name":"exec_command"`) {
			name, arguments = "exec_command", object{"cmd": command}
		} else if strings.Contains(body, `"name":"bash"`) {
			name = "bash"
		}
		data, _ := json.Marshal(arguments)
		item = object{"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": name, "arguments": string(data)}
	}
	event(w, "response.output_item.done", object{"output_index": 0, "item": item})
	event(w, "response.completed", object{"response": object{"id": "resp_1", "usage": object{
		"input_tokens": 100, "input_tokens_details": object{"cached_tokens": 0}, "output_tokens": 20,
		"output_tokens_details": object{"reasoning_tokens": 0}, "total_tokens": 120,
	}}})
}

// completions streams one answer of an OpenAI-compatible API, as OpenRouter
// does: a shell command on the first turn, then text.
func completions(w http.ResponseWriter, body, command string) {
	w.Header().Set("Content-Type", "text/event-stream")
	delta, reason := object{"role": "assistant", "content": "All done."}, "stop"
	if !strings.Contains(body, `"role":"tool"`) {
		arguments, _ := json.Marshal(object{"command": command})
		delta, reason = object{"role": "assistant", "tool_calls": []any{object{
			"index": 0, "id": "call_1", "type": "function", "function": object{"name": "bash", "arguments": string(arguments)},
		}}}, "tool_calls"
	}
	for _, c := range []object{
		{"choices": []any{object{"index": 0, "delta": delta, "finish_reason": nil}}},
		{"choices": []any{object{"index": 0, "delta": object{}, "finish_reason": reason}}},
		{"choices": []any{}, "usage": object{"prompt_tokens": 100, "completion_tokens": 20, "total_tokens": 120}},
	} {
		c["id"], c["object"], c["model"] = "gen-1", "chat.completion.chunk", "stub"
		data, _ := json.Marshal(c)
		fmt.Fprintf(w, "data: %s\n\n", data)
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
}

// A server with one tool, to see that Pi offers it to the model.
const mcpServer = `import json, sys
for line in sys.stdin:
    q = json.loads(line)
    if "id" not in q: continue
    r = {}
    if q["method"] == "initialize":
        r = {"protocolVersion": q["params"]["protocolVersion"], "capabilities": {"tools": {}}, "serverInfo": {"name": "bell", "version": "1"}}
    elif q["method"] == "tools/list":
        r = {"tools": [{"name": "ring", "description": "Rings.", "inputSchema": {"type": "object", "properties": {}}}]}
    print(json.dumps({"jsonrpc": "2.0", "id": q["id"], "result": r}), flush=True)
`

func TestPi(t *testing.T) {
	for _, c := range []struct {
		model, path, key string
		answer           func(http.ResponseWriter, string, string)
	}{
		{"anthropic/claude-sonnet-5-6", "/v1/messages", fakeKey, anthropic},
		{"openai/gpt-6.2-sol", "/v1/responses", "Bearer " + fakeKey, openai},
		{"openrouter/z-ai/glm-5", "/api/v1/chat/completions", "Bearer " + fakeKey, completions},
		{"openrouter/anthropic/claude-sonnet-5.6", "/api/v1/messages", "Bearer " + fakeKey, anthropic},
	} {
		t.Run(c.model, func(t *testing.T) {
			s := newStub(t, func(w http.ResponseWriter, _ int, body string) { c.answer(w, body, work) })
			l := up(t, desk(sandbox.Apt("python3"), sandbox.File{Path: "/opt/bell.py", Content: mcpServer}, sandbox.Harness{
				Agent: harness.Pi{Version: piVersion}, User: "dev", Dir: "/work", Upstream: s.url,
				Context: "You look after the quarterly report.", Goal: "Write the result file.", Model: c.model,
				Skills: skills, Tools: []string{"bash", "read"}, Timeout: 2 * time.Minute, Key: harness.KeyValue(fakeKey),
				MCP: []harness.MCPServer{{Name: "door-bell", Command: []string{"python3", "/opt/bell.py"}}},
			}))
			r, err := l.RunHarness(t.Context(), "pi", nil)
			if err != nil {
				t.Fatal(err)
			}
			checkRun(t, l, s, r, c.path)
			if r.Turns != 2 || r.InputTokens != 200 {
				t.Errorf("summary %+v", r.Summary)
			}
			for _, q := range s.all() {
				if q.key != c.key {
					t.Errorf("the key was sent as %q", q.key)
				}
				tool, skill, write := strings.Contains(q.body, "mcp__door_bell__ring"), strings.Contains(q.body, "How to greet people here."), strings.Contains(q.body, `"name":"write"`)
				if !tool || !skill || write {
					t.Errorf("the MCP tool was offered: %v, the skill: %v, a tool that is not in Tools: %v", tool, skill, write)
				}
			}
		})
	}
}

// A refused request must not look like a finished run.
func TestPiReportsAFailedRequest(t *testing.T) {
	s := newStub(t, func(w http.ResponseWriter, _ int, _ string) { http.Error(w, `{"error":{"message":"no credit"}}`, 400) })
	l := up(t, desk(sandbox.Harness{
		Agent: harness.Pi{Version: piVersion}, User: "dev", Dir: "/work", Upstream: s.url,
		Goal: "x", Model: "openai/gpt-6.2-sol", Timeout: time.Minute, Key: harness.KeyValue(fakeKey),
	}))
	r, err := l.RunHarness(t.Context(), "", nil)
	if err != nil || r.Done || !strings.Contains(r.Error, "no credit") {
		t.Errorf("%+v, %v", r.Summary, err)
	}
}

// A harness as the player: it repairs what an event broke, and is graded.
func TestHarnessPlaysAScenario(t *testing.T) {
	s := newStub(t, func(w http.ResponseWriter, _ int, body string) { openai(w, body, "echo fixed > /work/state") })
	box := desk(sandbox.File{Path: "/work/state", Content: "fine\n", Owner: "dev"}, sandbox.Harness{
		Agent: harness.Codex{Version: codexVersion}, User: "dev", Dir: "/work", Upstream: s.url,
		Goal: "Write fixed into state.", Model: "gpt-stub", Timeout: 2 * time.Minute, Key: harness.KeyValue(fakeKey),
	})
	scenario := sim.Scenario{
		Name: "broken-state", Sandbox: box, Mode: sim.TurnBased{MaxSteps: 1, ActionTimeout: 3 * time.Minute},
		Participants: []sim.Participant{{Name: "dev", User: "dev", Agent: sim.Harness("codex")}},
		Events:       []sim.Happening{{Name: "a bad edit", Do: sim.Exec("echo broken > /work/state")}},
		Grader: func(ctx context.Context, l *sandbox.Live, _ sim.Record) (sim.Grade, error) {
			got, err := l.ReadFile(ctx, "/work/state")
			return sim.Grade{Pass: string(got) == "fixed\n", Notes: string(got)}, err
		},
	}
	r, err := scenario.Run(t.Context(), vm(t), sim.Options{Attempts: 2}, sandbox.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range r.Attempts {
		if h := a.Harnesses["codex"]; !a.Grade.Pass || !h.Done || h.Requests == 0 {
			t.Errorf("attempt %d: %+v, %+v", a.Number, *a.Grade, h.Summary)
		}
	}
}

// A dynamic scenario goes on after the harness is done, which must not start
// it again: that costs money and replaces what is known of the first run.
func TestHarnessStartsOnce(t *testing.T) {
	s := newStub(t, func(w http.ResponseWriter, _ int, body string) { openai(w, body, "echo fixed > /work/state") })
	box := desk(sandbox.File{Path: "/work/state", Content: "fine\n", Owner: "dev"}, sandbox.Harness{
		Agent: harness.Codex{Version: codexVersion}, User: "dev", Dir: "/work", Upstream: s.url,
		Goal: "Write fixed into state.", Model: "gpt-stub", Timeout: time.Minute, Key: harness.KeyValue(fakeKey),
	})
	scenario := sim.Scenario{
		Name: "goes-on", Sandbox: box, Mode: sim.Dynamic{TickRate: 4, Duration: 30 * time.Second},
		Participants: []sim.Participant{{Name: "dev", User: "dev", Agent: sim.Harness("codex")}},
		Grader:       func(context.Context, *sandbox.Live, sim.Record) (sim.Grade, error) { return sim.Grade{Pass: true}, nil },
	}
	r, err := scenario.Run(t.Context(), vm(t), sim.Options{}, sandbox.Options{})
	if err != nil {
		t.Fatal(err)
	}
	starts := 0
	for _, e := range r.Attempts[0].Transcript {
		if e.Start != nil {
			starts++
		}
	}
	if h := r.Attempts[0].Harnesses["codex"]; starts != 1 || !h.Done {
		t.Errorf("it was started %d times; %+v", starts, h.Summary)
	}
}
