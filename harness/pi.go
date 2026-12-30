package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
)

// Pi runs Pi (pi.dev) in JSON mode. The version must be exact.
//
// Pi works with many providers, so its Model starts with the one to use:
// "anthropic/claude-sonnet-5-6", "openai/gpt-6.2-sol" or
// "openrouter/z-ai/glm-5". A thinking level can follow, as in ":high".
type Pi struct{ Version string }

const piDir = "/opt/pi"

func (Pi) Name() string { return "pi" }

func (p Pi) Install(arch string) (Package, error) {
	cpu, err := npmArch(arch)
	release := "https://github.com/earendil-works/pi/releases/download/v" + p.Version + "/"
	return Package{
		Name: "pi", Version: p.Version, URL: release + "pi-linux-" + cpu + ".tar.gz", Sums: release + "SHA256SUMS",
		Strip: "pi/", Into: piDir, Program: piDir + "/pi",
	}, err
}

// piProvider is a provider with what Pi needs to be told about it.
type piProvider struct {
	Provider
	env  string // holds the key
	base string // path of its API, which Pi adds to
}

var piProviders = map[string]piProvider{
	"anthropic": {Provider{
		Upstream: "https://api.anthropic.com", Requests: []string{"POST /v1/messages"}, Header: "X-Api-Key",
	}, "ANTHROPIC_API_KEY", ""},
	"openai": {Provider{
		Upstream: "https://api.openai.com", Requests: []string{"POST /v1/responses"}, Header: "Authorization", Prefix: "Bearer ",
	}, "OPENAI_API_KEY", "/v1"},
	"openrouter": {Provider{
		Upstream: "https://openrouter.ai", Requests: []string{"POST /api/v1/chat/completions"}, Header: "Authorization", Prefix: "Bearer ",
	}, "OPENROUTER_API_KEY", "/api/v1"},
}

var piThinking = []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}

func piModel(model string) (name string, p piProvider, err error) {
	name, id, _ := strings.Cut(model, "/")
	p, ok := piProviders[name]
	if !ok || id == "" {
		return "", p, fmt.Errorf("Model %q must start with its provider: anthropic/, openai/ or openrouter/", model)
	}
	// Pi speaks Anthropic's protocol to Claude on OpenRouter, and then adds
	// the version to the path itself.
	if name == "openrouter" && strings.HasPrefix(strings.TrimPrefix(id, "~"), "anthropic/") && !strings.Contains(id, ":batch") {
		p.base, p.Requests = "/api", []string{"POST /api/v1/messages"}
	}
	// A thinking level is Pi's own and not part of the name.
	p.Model = id
	if at := strings.LastIndex(id, ":"); at > 0 && slices.Contains(piThinking, id[at+1:]) {
		p.Model = id[:at]
	}
	p.KeyEnv = p.env
	return name, p, nil
}

func (Pi) Provider(model string) (Provider, error) {
	_, p, err := piModel(model)
	return p.Provider, err
}

func (Pi) Configure(j Job) (Config, error) {
	if j.MaxTurns > 0 {
		return Config{}, errors.New("Pi has no turn limit; use MaxRequests or Timeout")
	}
	name, p, err := piModel(j.Model)
	if err != nil {
		return Config{}, err
	}
	home := path.Join(j.Home, ".pi/agent")
	c := Config{
		Args: []string{j.Program, "--mode", "json", "--no-session", "--model", j.Model},
		// Offline means no update check, model list or helper downloads.
		Env:   map[string]string{"PI_CODING_AGENT_DIR": home, "PI_OFFLINE": "1", p.env: Placeholder},
		Input: []byte(j.Goal),
	}
	models, err := json.Marshal(map[string]any{"providers": map[string]any{name: map[string]any{"baseUrl": j.Proxy + p.base}}})
	if err != nil {
		return c, err
	}
	c.Files = append(c.Files, File{Path: path.Join(home, "models.json"), Data: models})
	tools := append([]string{}, j.Tools...)
	if len(j.MCP) > 0 {
		servers := map[string]any{}
		for _, m := range j.MCP {
			if len(m.Command) == 0 || !bareKey.MatchString(m.Name) {
				return c, fmt.Errorf("MCP server %q needs a Command and a name of letters, digits, _ or -", m.Name)
			}
			// Shown to the model like any other tool, not only to scripts.
			e := mcpEntry(m)
			e["exposure"] = "direct"
			servers[m.Name] = e
			if len(tools) > 0 {
				tools = append(tools, "mcp__"+strings.ReplaceAll(m.Name, "-", "_")+"__*")
			}
		}
		data, err := json.Marshal(map[string]any{"mcpServers": servers})
		if err != nil {
			return c, err
		}
		c.Files = append(c.Files, File{Path: path.Join(home, "mcp.json"), Data: data})
	}
	if len(tools) > 0 {
		c.Args = append(c.Args, "--tools", strings.Join(tools, ","))
	}
	if j.Context != "" {
		c.Files = append(c.Files, File{Path: path.Join(home, "AGENTS.md"), Data: []byte(j.Context)})
	}
	skills, err := skillFiles(j.Skills, path.Join(home, "skills"))
	c.Files = append(c.Files, skills...)
	return c, err
}

// Summary reads the messages, because Pi exits with 0 after a failed request
// too.
func (Pi) Summary(stdout []byte) Summary {
	var s Summary
	settled, stop := false, ""
	for line := range jsonLines(stdout) {
		var m struct {
			Type    string
			Aborted bool
			Message struct {
				Role         string
				Content      json.RawMessage
				StopReason   string
				ErrorMessage string
				Usage        struct {
					Input, Output, CacheRead, CacheWrite int
					Cost                                 struct{ Total float64 }
				}
			}
		}
		if json.Unmarshal(line, &m) != nil {
			continue
		}
		switch m.Type {
		case "message_end":
			u := m.Message.Usage
			s.InputTokens += u.Input + u.CacheRead + u.CacheWrite
			s.OutputTokens += u.Output
			s.CostUSD += u.Cost.Total
			if m.Message.Role != "assistant" {
				continue
			}
			s.Turns++
			stop, s.Error = m.Message.StopReason, m.Message.ErrorMessage
			var parts []struct{ Type, Text string }
			_ = json.Unmarshal(m.Message.Content, &parts)
			var text []string
			for _, p := range parts {
				if p.Type == "text" {
					text = append(text, p.Text)
				}
			}
			if len(text) > 0 {
				s.Text = strings.Join(text, "\n")
			}
		case "agent_settled":
			settled = !m.Aborted
		}
	}
	s.Done = settled && stop == "stop"
	switch {
	case s.Done:
		s.Error = ""
	case s.Error == "" && stop == "":
		s.Error = "it ended without a result"
	case s.Error == "":
		s.Error = "it stopped early: " + stop
	}
	return s
}
