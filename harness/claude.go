package harness

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strconv"
	"strings"
)

// ClaudeCode runs Claude Code in print mode. The version must be exact.
type ClaudeCode struct{ Version string }

const claudeDir = "/opt/claude-code"

func (ClaudeCode) Name() string { return "claude-code" }

func (c ClaudeCode) Install(arch string) (Package, error) {
	cpu, err := npmArch(arch)
	return Package{
		Name: "@anthropic-ai/claude-code-linux-" + cpu, Version: c.Version,
		Strip: "package/", Into: claudeDir, Program: claudeDir + "/claude",
	}, err
}

// claudeFamilies are names for whatever model is current.
var claudeFamilies = []string{"sonnet", "opus", "haiku", "fable"}

func (ClaudeCode) Provider(model string) (Provider, error) {
	name := strings.TrimSuffix(model, "[1m]") // asks for the larger context
	if slices.Contains(append([]string{"", "default", "best", "opusplan"}, claudeFamilies...), name) {
		return Provider{}, fmt.Errorf("Model must be a full name such as claude-sonnet-5-6, not %q, which changes over time", model)
	}
	return Provider{
		Upstream: "https://api.anthropic.com",
		Requests: []string{"POST /v1/messages", "POST /v1/messages/count_tokens"},
		Header:   "X-Api-Key", KeyEnv: "ANTHROPIC_API_KEY",
		Model: name,
	}, nil
}

func (ClaudeCode) Configure(j Job) (Config, error) {
	c := Config{
		Args: []string{
			j.Program, "-p", "--output-format", "stream-json", "--verbose",
			// The sandbox is the boundary, and nobody is there to answer.
			"--dangerously-skip-permissions", "--no-session-persistence",
		},
		Env: map[string]string{
			"ANTHROPIC_BASE_URL": j.Proxy, "ANTHROPIC_API_KEY": Placeholder,
			"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1", "DISABLE_UPDATES": "1",
			// A run is about the declared model. It fails rather than go on
			// with another one.
			"CLAUDE_CODE_DISABLE_REFUSAL_FALLBACK": "1", "CLAUDE_CODE_DISABLE_MODEL_ACCESS_FALLBACK": "1",
		},
		Input: []byte(j.Goal),
	}
	c.Args = append(c.Args, "--model", j.Model)
	// It asks for a family by name for small jobs and for subagents.
	for _, family := range claudeFamilies {
		use := j.Model
		if i := slices.IndexFunc(j.OtherModels, func(m string) bool { return strings.Contains(m, family) }); i >= 0 && !strings.Contains(j.Model, family) {
			use = j.OtherModels[i]
		}
		c.Env["ANTHROPIC_DEFAULT_"+strings.ToUpper(family)+"_MODEL"] = use
	}
	if j.MaxTurns > 0 {
		c.Args = append(c.Args, "--max-turns", strconv.Itoa(j.MaxTurns))
	}
	if len(j.Tools) > 0 {
		c.Args = append(c.Args, "--tools", strings.Join(j.Tools, ","))
	}
	if j.Context != "" {
		// The managed file: the agent can read it and not change it.
		c.Files = append(c.Files, File{Path: "/etc/claude-code/CLAUDE.md", Data: []byte(j.Context)})
	}
	servers := map[string]any{}
	for _, m := range j.MCP {
		if len(m.Command) == 0 {
			return c, fmt.Errorf("MCP server %q has no Command", m.Name)
		}
		servers[m.Name] = mcpEntry(m)
	}
	data, err := json.Marshal(map[string]any{"mcpServers": servers})
	if err != nil {
		return c, err
	}
	c.Files = append(c.Files, File{Path: "/etc/claude-code/mcp.json", Data: data})
	c.Args = append(c.Args, "--strict-mcp-config", "--mcp-config", "/etc/claude-code/mcp.json")
	skills, err := skillFiles(j.Skills, path.Join(j.Home, ".claude/skills"))
	c.Files = append(c.Files, skills...)
	return c, err
}

func (ClaudeCode) Summary(stdout []byte) Summary {
	s := Summary{Error: "it ended without a result"}
	for line := range jsonLines(stdout) {
		var m struct {
			Type    string
			Subtype string
			IsError bool `json:"is_error"`
			Result  string
			Errors  []string
			Turns   int     `json:"num_turns"`
			Cost    float64 `json:"total_cost_usd"`
			Usage   struct {
				Input   int `json:"input_tokens"`
				Created int `json:"cache_creation_input_tokens"`
				Cached  int `json:"cache_read_input_tokens"`
				Output  int `json:"output_tokens"`
			}
		}
		if json.Unmarshal(line, &m) != nil || m.Type != "result" {
			continue
		}
		s = Summary{
			Done: !m.IsError && m.Subtype == "success", Text: m.Result, Turns: m.Turns, CostUSD: m.Cost,
			InputTokens: m.Usage.Input + m.Usage.Created + m.Usage.Cached, OutputTokens: m.Usage.Output,
		}
		if !s.Done {
			s.Error = strings.TrimSpace(m.Subtype + " " + m.Result + " " + strings.Join(m.Errors, "; "))
		}
	}
	return s
}

// mcpEntry is a server in the format that MCP clients share. They refuse null
// for env.
func mcpEntry(m MCPServer) map[string]any {
	e := map[string]any{"command": m.Command[0], "args": m.Command[1:]}
	if len(m.Env) > 0 {
		e["env"] = m.Env
	}
	return e
}

func npmArch(arch string) (string, error) {
	switch arch {
	case "amd64":
		return "x64", nil
	case "arm64":
		return "arm64", nil
	}
	return "", fmt.Errorf("there is no build for %s", arch)
}

func skillFiles(tree fs.FS, dir string) ([]File, error) {
	if tree == nil {
		return nil, nil
	}
	folders, err := fs.ReadDir(tree, ".")
	if err != nil {
		return nil, fmt.Errorf("skills: %w", err)
	}
	for _, f := range folders {
		if _, err := fs.Stat(tree, path.Join(f.Name(), "SKILL.md")); err != nil {
			return nil, fmt.Errorf("skills: %s has no SKILL.md", f.Name())
		}
	}
	if len(folders) == 0 {
		return nil, errors.New("skills: the folder is empty")
	}
	var files []File
	err = fs.WalkDir(tree, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(tree, name)
		files = append(files, File{Path: path.Join(dir, name), Data: data})
		return err
	})
	return files, err
}

func jsonLines(data []byte) func(func([]byte) bool) {
	return func(yield func([]byte) bool) {
		s := bufio.NewScanner(bytes.NewReader(data))
		s.Buffer(nil, 16<<20)
		for s.Scan() {
			if line := bytes.TrimSpace(s.Bytes()); len(line) > 0 && line[0] == '{' && !yield(line) {
				return
			}
		}
	}
}
