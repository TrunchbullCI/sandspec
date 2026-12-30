// Package harness knows how to install, configure and run coding agents.
package harness

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// Agent is a coding agent: [ClaudeCode], [Codex], [Pi], or your own implementation.
type Agent interface {
	// Name is used in paths and messages.
	Name() string
	// Install returns the program to download for an architecture, which is
	// "amd64" or "arm64".
	Install(arch string) (Package, error)
	// Configure returns the files the agent reads and the command that runs
	// it once.
	Configure(Job) (Config, error)
	// Provider is where its requests for a model go. It fails for a name
	// that does not say exactly which model that is.
	Provider(model string) (Provider, error)
	// Summary reads the result of a run from its standard output.
	Summary(stdout []byte) Summary
}

// Named returns a built-in agent by its Name. Without a version it is the one
// that this version of the library was tested with.
func Named(name, version string) (Agent, error) {
	switch name {
	case "claude-code":
		return ClaudeCode{Version: cmp.Or(version, "2.1.358")}, nil
	case "codex":
		return Codex{Version: cmp.Or(version, "0.180.0")}, nil
	case "pi":
		return Pi{Version: cmp.Or(version, "1.12.0")}, nil
	}
	return nil, fmt.Errorf("there is no built-in agent %q, only claude-code, codex and pi", name)
}

// Describe returns what to call an agent, and its version.
func Describe(a Agent) (title, version string) {
	switch a := a.(type) {
	case ClaudeCode:
		return "Claude Code", a.Version
	case Codex:
		return "Codex", a.Version
	case Pi:
		return "Pi", a.Version
	}
	pkg, _ := a.Install("amd64")
	return a.Name(), pkg.Version
}

// Package is a tarball that holds a ready program. It comes from the npm
// registry, or from URL when that is set.
type Package struct {
	Name    string // such as "@openai/codex"
	Version string
	URL     string // of a .tar.gz
	Sums    string // of a file in the format of sha256sum that lists it
	Strip   string // path in the tarball that becomes Into
	Into    string
	Program string // the program's path in the sandbox
}

// Job is what one run needs to know.
type Job struct {
	Home    string // of the user
	Dir     string
	Context string
	Goal    string
	Model   string
	// OtherModels may be used as well as Model.
	OtherModels []string
	Skills      fs.FS
	MCP         []MCPServer
	Tools       []string
	MaxTurns    int
	Proxy       string // base address that stands for the provider
	Program     string
}

// MCPServer is a server that runs inside the sandbox as the agent.
type MCPServer struct {
	Name    string
	Command []string
	Env     map[string]string
}

// Config is how to run an agent. Root owns the files unless Owned is set.
type Config struct {
	Files []File
	Args  []string
	Env   map[string]string // one of them has Placeholder as the key
	Input []byte
}

// File is a file the agent reads.
type File struct {
	Path string
	Data []byte
	// Owned gives the file to the agent's user, for state it has to update.
	Owned bool
}

// Provider is a model API.
type Provider struct {
	Upstream string   // such as "https://api.anthropic.com"
	Requests []string // the only ones the agent needs, such as "POST /v1/messages"; the first is where models answer
	Model    string   // its name in requests
	Header   string   // carries the key
	Prefix   string   // before the key
	KeyEnv   string   // the variable that usually holds the key
}

// Summary is what an agent said about its own run.
type Summary struct {
	Done         bool    `json:"done"` // finished without an error of its own
	Text         string  `json:"text,omitempty"`
	Error        string  `json:"error,omitempty"`
	Turns        int     `json:"turns,omitempty"`
	InputTokens  int     `json:"input_tokens,omitempty"`
	OutputTokens int     `json:"output_tokens,omitempty"`
	CostUSD      float64 `json:"cost_usd,omitempty"` // zero when the agent does not say
}

// Placeholder stands for the key in [Config].Env. When the agent starts, a
// token takes its place that works for this one run and only with the proxy.
const Placeholder = "added-outside-the-sandbox"

// Key finds an API key when a sandbox starts. It is kept in memory outside the
// sandbox and never written anywhere.
type Key struct {
	name  string
	value string
}

// KeyFromEnv reads the key from a variable of your program.
func KeyFromEnv(name string) Key { return Key{name: name} }

// KeyValue uses a key you already hold.
func KeyValue(value string) Key { return Key{value: value} }

// IsZero reports whether no key was declared.
func (k Key) IsZero() bool { return k == Key{} }

// Read returns the key.
func (k Key) Read() (string, error) {
	if k.value != "" {
		return k.value, nil
	}
	if v := os.Getenv(k.name); v != "" {
		return v, nil
	}
	return "", errors.New("the environment variable " + k.name + " is not set")
}

// String keeps the key out of logs.
func (k Key) String() string {
	if k.name != "" {
		return "key from " + k.name
	}
	return "key"
}

// GoString keeps the key out of logs.
func (k Key) GoString() string { return k.String() }
