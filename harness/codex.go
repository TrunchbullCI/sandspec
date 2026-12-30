package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
)

// Codex runs "codex exec". The version must be exact.
type Codex struct{ Version string }

const codexDir = "/opt/codex"

func (Codex) Name() string { return "codex" }

func (c Codex) Install(arch string) (Package, error) {
	cpu, err := npmArch(arch)
	triple := map[string]string{"x64": "x86_64", "arm64": "aarch64"}[cpu] + "-unknown-linux-musl"
	return Package{
		Name: "@openai/codex", Version: c.Version + "-linux-" + cpu,
		Strip: "package/vendor/" + triple + "/", Into: codexDir, Program: codexDir + "/bin/codex",
	}, err
}

func (Codex) Provider(model string) (Provider, error) {
	return Provider{
		Upstream: "https://api.openai.com",
		Requests: []string{"POST /v1/responses", "POST /v1/responses/compact", "GET /v1/models"},
		Header:   "Authorization", Prefix: "Bearer ", KeyEnv: "OPENAI_API_KEY",
		Model: model,
	}, nil
}

var bareKey = regexp.MustCompile("^[A-Za-z0-9_-]+$")

func (Codex) Configure(j Job) (Config, error) {
	if j.MaxTurns > 0 {
		return Config{}, errors.New("Codex has no turn limit; use MaxRequests or Timeout")
	}
	if len(j.Tools) > 0 {
		return Config{}, errors.New("Codex cannot be limited to a list of tools")
	}
	home := path.Join(j.Home, ".codex")
	c := Config{
		Args: []string{
			j.Program, "exec", "--json", "--ephemeral", "--skip-git-repo-check",
			// The sandbox is the boundary. Codex's own needs privileges
			// that an agent does not get here.
			"--dangerously-bypass-approvals-and-sandbox", "-C", j.Dir, "-",
		},
		Env:   map[string]string{"CODEX_HOME": home, "SIMBOX_KEY": Placeholder},
		Input: []byte(j.Goal),
	}
	var b strings.Builder
	q := func(v any) string {
		data, _ := json.Marshal(v) // TOML strings and arrays read the same
		return string(data)
	}
	fmt.Fprintf(&b, "model = %s\n", q(j.Model))
	fmt.Fprintf(&b, "model_provider = \"simbox\"\nweb_search = \"disabled\"\ncheck_for_update_on_startup = false\n")
	fmt.Fprintf(&b, "\n[analytics]\nenabled = false\n")
	fmt.Fprintf(&b, "\n[model_providers.simbox]\nname = \"simbox\"\nbase_url = %s\nenv_key = \"SIMBOX_KEY\"\nwire_api = \"responses\"\nsupports_websockets = false\n", q(j.Proxy+"/v1"))
	for _, m := range j.MCP {
		if len(m.Command) == 0 || !bareKey.MatchString(m.Name) {
			return c, fmt.Errorf("MCP server %q needs a Command and a name of letters, digits, _ or -", m.Name)
		}
		fmt.Fprintf(&b, "\n[mcp_servers.%s]\ncommand = %s\nargs = %s\n", m.Name, q(m.Command[0]), q(append([]string{}, m.Command[1:]...)))
		if len(m.Env) > 0 {
			fmt.Fprintf(&b, "[mcp_servers.%s.env]\n", m.Name)
			for _, k := range slices.Sorted(maps.Keys(m.Env)) {
				fmt.Fprintf(&b, "%s = %s\n", q(k), q(m.Env[k]))
			}
		}
	}
	c.Files = append(c.Files, File{Path: path.Join(home, "config.toml"), Data: []byte(b.String()), Owned: true})
	if j.Context != "" {
		c.Files = append(c.Files, File{Path: path.Join(home, "AGENTS.md"), Data: []byte(j.Context)})
	}
	skills, err := skillFiles(j.Skills, path.Join(j.Home, ".agents/skills"))
	c.Files = append(c.Files, skills...)
	return c, err
}

func (Codex) Summary(stdout []byte) Summary {
	var s Summary
	for line := range jsonLines(stdout) {
		var m struct {
			Type    string
			Message string
			Error   struct{ Message string }
			Item    struct{ Type, Text string }
			Usage   struct {
				Input  int `json:"input_tokens"`
				Output int `json:"output_tokens"`
			}
		}
		if json.Unmarshal(line, &m) != nil {
			continue
		}
		switch m.Type {
		case "item.completed":
			if m.Item.Type == "agent_message" {
				s.Text = m.Item.Text
			}
		case "turn.completed":
			s.Done, s.Error = true, ""
			s.Turns++
			s.InputTokens += m.Usage.Input
			s.OutputTokens += m.Usage.Output
		case "turn.failed":
			s.Done, s.Error = false, m.Error.Message
		case "error":
			s.Error = m.Message
		}
	}
	if !s.Done && s.Error == "" {
		s.Error = "it ended without a result"
	}
	return s
}
