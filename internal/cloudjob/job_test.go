package cloudjob

import (
	"encoding/json"
	"strings"
	"testing"
)

func good() Job {
	return Job{Version: Version, ID: "shop-20261227-101112-abcdef", Repository: "acme/shop-sims", Commit: strings.Repeat("a", 40),
		Directory: ".", Scenario: "fix-the-shop", Agents: []string{"claude-code=m"}, Attempts: 2, Parallel: 1, TTLSeconds: 3600}
}

func TestValidate(t *testing.T) {
	if err := good().Validate(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Job){
		"other version":      func(j *Job) { j.Version++ },
		"path in ID":         func(j *Job) { j.ID = "../other" },
		"URL":                func(j *Job) { j.Repository = "https://github.com/acme/shop" },
		"repository up":      func(j *Job) { j.Repository = "acme/.." },
		"option":             func(j *Job) { j.Repository = "--upload-pack=x/y" },
		"branch":             func(j *Job) { j.Commit = "main" },
		"short commit":       func(j *Job) { j.Commit = "abcdef1" },
		"directory up":       func(j *Job) { j.Directory = "../x" },
		"directory detour":   func(j *Job) { j.Directory = "a/../../x" },
		"absolute directory": func(j *Job) { j.Directory = "/etc" },
		"flag as scenario":   func(j *Job) { j.Scenario = "--host=fly" },
		"nobody":             func(j *Job) { j.Agents = nil },
		"no attempts":        func(j *Job) { j.Attempts = 0 },
		"short life":         func(j *Job) { j.TTLSeconds = 10 },
	} {
		j := good()
		change(&j)
		if j.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestParse(t *testing.T) {
	data, _ := json.Marshal(good())
	if _, err := Parse(data); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"", "{}", string(data) + "{}", strings.Replace(string(data), "{", `{"env":{"A":"b"},`, 1)} {
		if _, err := Parse([]byte(text)); err == nil {
			t.Errorf("accepted %q", text)
		}
	}
}

func TestKeyNames(t *testing.T) {
	for _, name := range []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "GOOGLE_API_KEY", "GITHUB_TOKEN", GitToken} {
		if err := CheckKeyName(name); err != nil {
			t.Error(err)
		}
	}
	for _, name := range []string{"", "lower", "A B", "PATH", "HOME", "AWS_SECRET_ACCESS_KEY", "LD_PRELOAD", "GOFLAGS", "GIT_SSH_COMMAND", "SIMBOX_TEMPLATE", "CGO_ENABLED"} {
		if CheckKeyName(name) == nil {
			t.Errorf("accepted %q", name)
		}
	}
}
