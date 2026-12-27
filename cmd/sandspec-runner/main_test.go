package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TrunchbullCI/sandspec/internal/cloudjob"
)

const (
	modelKey = "sk-test-model-key-0123456789"
	gitToken = "ghp-test-git-token-0123456789"
)

// memory stands for the bucket and the secret of a stack.
type memory struct {
	files   map[string][]byte
	secrets map[string]string
	saves   int
}

func (*memory) name() string { return "aws" }

func (*memory) environment() []string { return amazon{}.environment() }

// stopAsked is like Google Cloud, where a file asks for an end.
func (m *memory) stopAsked(_ context.Context, key string) bool {
	_, ok := m.files[key]
	return ok
}

func (m *memory) read(_ context.Context, key string) ([]byte, error) {
	if data, ok := m.files[key]; ok {
		return data, nil
	}
	return nil, fmt.Errorf("no %s", key)
}

func (m *memory) write(ctx context.Context, key string, data []byte) error {
	m.files[key] = bytes.Clone(data)
	m.saves++
	return ctx.Err()
}

func (m *memory) upload(ctx context.Context, dir, key string) error {
	return filepath.WalkDir(dir, func(name string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(name)
		rel, _ := filepath.Rel(dir, name)
		m.files[key+"/"+filepath.ToSlash(rel)] = data
		return err
	})
}

func (m *memory) keys(context.Context) (map[string]string, error) {
	all := map[string]string{}
	for k, v := range m.secrets {
		all[k] = v
	}
	return all, nil
}

// simulation stands for a program made with sandspec.
const simulation = `package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	if os.Args[1] == "down" { // in the runner's folder; the first try fails
		file, _ := os.OpenFile("swept", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		before, _ := file.Stat()
		fmt.Fprintln(file, os.Args[1:], os.Getenv("SIMBOX_TEMPLATE"), os.Getenv("ANTHROPIC_API_KEY"))
		if before.Size() == 0 {
			os.Exit(1)
		}
		return
	}
	out := ""
	for i, a := range os.Args {
		if a == "--out" {
			out = os.Args[i+1]
		}
	}
	os.MkdirAll(out, 0o755)
	save := func(finished any) {
		data, _ := json.Marshal(map[string]any{"finished_at": finished, "agents": []int{1, 2}, "attempts": []int{1}, "plan": map[string]int{"attempts_per_agent": 3}})
		os.WriteFile(out+"/result.json", data, 0o600)
	}
	seen, _ := json.Marshal(map[string]any{"args": os.Args[1:], "env": os.Environ()})
	os.WriteFile(out+"/seen.json", seen, 0o600)
	save(nil)
	fmt.Println("my key is", os.Getenv("ANTHROPIC_API_KEY"))
	switch os.Args[len(os.Args)-1] {
	case "wait":
		stop := make(chan os.Signal, 1)
		signal.Notify(stop, syscall.SIGTERM)
		select {
		case <-stop:
			fmt.Println("removed the VMs")
		case <-time.After(30 * time.Second):
		}
		os.Exit(1)
	case "crash":
		os.Exit(3)
	case "broke": // an attempt broke, and the rest is there
		save(time.Now())
		os.Exit(1)
	}
	save(time.Now())
}
`

func setup(t *testing.T, scenario string) (*config, *memory, cloudjob.Job) {
	t.Helper()
	root := t.TempDir()
	repo := filepath.Join(root, "github", "acme", "sims")
	dir := filepath.Join(repo, "shop")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"main.go": simulation, "go.mod": "module sims\n\ngo 1.21\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(root, filepath.Join(repo, "out")); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "--quiet")
	git("config", "uploadpack.allowAnySHA1InWant", "true")
	git("add", ".")
	git("commit", "--quiet", "-m", "one")
	job := cloudjob.Job{Version: 1, ID: "shop-1", Repository: "acme/sims", Commit: git("rev-parse", "HEAD"), Directory: "shop",
		Scenario: scenario, Agents: []string{"claude-code=m"}, Scripts: []string{"fix=echo hi; true"}, Attempts: 3, Parallel: 2, TTLSeconds: 1800}
	// What the runner plays is the commit, not the newest state.
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("commit", "--quiet", "-am", "two")
	m := &memory{files: map[string][]byte{}, secrets: map[string]string{"ANTHROPIC_API_KEY": modelKey, cloudjob.GitToken: gitToken}}
	c := &config{cloud: m, id: job.ID, repositories: []string{"other/repo", "Acme/Sims"}, template: "lt-1:4", region: "eu-west-1", size: "t3.medium",
		maxParallel: 3, maxTime: time.Hour, work: filepath.Join(root, "work"), github: "file://" + filepath.Join(root, "github") + "/",
		every: 50 * time.Millisecond, stopTimeout: 10 * time.Second, sweepTimeout: 10 * time.Second}
	return c, m, job
}

func (m *memory) put(j cloudjob.Job) {
	data, _ := json.Marshal(j)
	m.files[cloudjob.Folder(j.ID)+"/job.json"] = data
}

func (m *memory) status(t *testing.T) (s cloudjob.Status) {
	t.Helper()
	if err := json.Unmarshal(m.files["runs/shop-1/status.json"], &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestRun(t *testing.T) {
	t.Setenv("AWS_REGION", "eu-west-1")
	t.Setenv("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "/creds")
	t.Setenv("UNRELATED", "x")
	c, m, job := setup(t, "fix-the-shop")
	m.put(job)
	var console bytes.Buffer
	if err := c.run(t.Context(), &console); err != nil {
		t.Fatal(err, console.String())
	}
	s := m.status(t)
	if s.State != cloudjob.Done || s.Done != 1 || s.Planned != 6 || s.Finished == nil || s.Error != "" {
		t.Errorf("status: %+v", s)
	}
	var seen struct{ Args, Env []string }
	if err := json.Unmarshal(m.files["runs/shop-1/results/seen.json"], &seen); err != nil {
		t.Fatal(err)
	}
	args := strings.Join(seen.Args, " ")
	for _, want := range []string{"compare --host aws --region eu-west-1 --size t3.medium --attempts 3 --parallel 2 --ttl 30m0s", "--agent=claude-code=m", "--try=fix=echo hi; true", " fix-the-shop"} {
		if !strings.Contains(args, want) {
			t.Errorf("no %q in %q", want, args)
		}
	}
	env := strings.Join(seen.Env, "\n")
	for _, want := range []string{"ANTHROPIC_API_KEY=" + modelKey, "SIMBOX_TEMPLATE=lt-1:4", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI=/creds"} {
		if !strings.Contains(env, want) {
			t.Errorf("the simulation has no %s", want)
		}
	}
	for _, no := range []string{gitToken, "UNRELATED"} {
		if strings.Contains(env, no) {
			t.Errorf("the simulation can see %s", no)
		}
	}
	log := string(m.files["runs/shop-1/runner.log"])
	if !strings.Contains(log, "my key is "+removed) {
		t.Errorf("log: %s", log)
	}
	for name, text := range map[string]string{"log": log, "console": console.String(), "status": string(m.files["runs/shop-1/status.json"])} {
		if strings.Contains(text, modelKey) || strings.Contains(text, gitToken) {
			t.Errorf("a key is in the %s", name)
		}
	}
}

func TestEndings(t *testing.T) {
	for scenario, state := range map[string]string{"crash": cloudjob.Failed, "broke": cloudjob.Done} {
		c, m, job := setup(t, scenario)
		m.put(job)
		if err := c.run(t.Context(), &bytes.Buffer{}); err == nil {
			t.Errorf("%s: no error", scenario)
		}
		if s := m.status(t); s.State != state || s.Error == "" || s.Done != 1 {
			t.Errorf("%s: %+v", scenario, s)
		}
	}
}

func TestStop(t *testing.T) {
	c, m, job := setup(t, "wait")
	m.put(job)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	console := writer(func(p []byte) {
		if bytes.Contains(p, []byte("my key is")) {
			stop()
		}
	})
	if err := c.run(ctx, console); err == nil {
		t.Error("no error")
	}
	if s := m.status(t); s.State != cloudjob.Stopped || s.Done != 1 || s.Finished == nil {
		t.Errorf("%+v", s)
	}
	if log := string(m.files["runs/shop-1/runner.log"]); !strings.Contains(log, "removed the VMs") {
		t.Errorf("the simulation had no time to clean up: %s", log)
	}
	if _, ok := m.files["runs/shop-1/results/result.json"]; !ok {
		t.Error("the attempts so far are lost")
	}
}

func TestStopWithAFile(t *testing.T) {
	c, m, job := setup(t, "wait")
	m.put(job)
	m.files["runs/shop-1/stop"] = []byte("stop")
	if err := c.run(t.Context(), &bytes.Buffer{}); err == nil {
		t.Error("no error")
	}
	if s := m.status(t); s.State != cloudjob.Stopped || s.Finished == nil {
		t.Errorf("%+v", s)
	}
}

const down = "[down --all --host aws --region eu-west-1 --size t3.medium] lt-1:4 \n"

func TestSweepAfterACrash(t *testing.T) {
	c, m, job := setup(t, "crash")
	m.put(job)
	if err := c.run(t.Context(), &bytes.Buffer{}); err == nil {
		t.Error("no error")
	}
	if text, _ := os.ReadFile(filepath.Join(c.work, "swept")); string(text) != down {
		t.Errorf("sweep: %q", text)
	}
}

// The runner itself was killed, and left a status that says it is running.
func TestRecover(t *testing.T) {
	c, m, job := setup(t, "fix-the-shop")
	m.put(job)
	if err := c.run(t.Context(), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	finished := m.status(t)
	if err := c.recover(t.Context(), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if s := m.status(t); s.State != cloudjob.Done || !s.Updated.Equal(finished.Updated) {
		t.Errorf("it changed the status of a run that had ended: %+v", s)
	}
	if text, _ := os.ReadFile(filepath.Join(c.work, "swept")); string(text) != down+down {
		t.Errorf("it did not try again: %q", text)
	}

	data, _ := json.Marshal(cloudjob.Status{State: cloudjob.Running, Started: finished.Started, Planned: 6})
	m.files["runs/shop-1/status.json"] = data
	delete(m.files, "runs/shop-1/results/result.json")
	delete(m.files, "runs/shop-1/runner.log")
	if err := c.recover(t.Context(), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if s := m.status(t); s.State != cloudjob.Failed || s.Finished == nil || s.Done != 1 || s.Planned != 6 || s.Error == "" {
		t.Errorf("%+v", s)
	}
	for _, name := range []string{"runs/shop-1/results/result.json", "runs/shop-1/runner.log"} {
		if _, ok := m.files[name]; !ok {
			t.Errorf("%s was not saved", name)
		}
	}
}

type writer func([]byte)

func (w writer) Write(p []byte) (int, error) { w(p); return len(p), nil }

func TestRefuse(t *testing.T) {
	for name, change := range map[string]func(*cloudjob.Job, *memory){
		"does not allow the repository": func(j *cloudjob.Job, _ *memory) { j.Repository = "evil/sims" },
		"at a time":                     func(j *cloudjob.Job, _ *memory) { j.Parallel = 4 },
		"live longer":                   func(j *cloudjob.Job, _ *memory) { j.TTLSeconds = 7200 },
		"another run":                   func(j *cloudjob.Job, _ *memory) { j.ID = "shop-2" },
		"leads out":                     func(j *cloudjob.Job, _ *memory) { j.Directory = "out" },
		"reserved":                      func(_ *cloudjob.Job, m *memory) { m.secrets["LD_PRELOAD"] = "x" },
	} {
		c, m, job := setup(t, "fix-the-shop")
		change(&job, m)
		data, _ := json.Marshal(job)
		m.files["runs/shop-1/job.json"] = data
		err := c.run(t.Context(), &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
		if s := m.status(t); s.State != cloudjob.Failed || s.Error == "" {
			t.Errorf("%s: %+v", name, s)
		}
		if _, ok := m.files["runs/shop-1/results/seen.json"]; ok {
			t.Errorf("%s: it played anyway", name)
		}
	}
}

func TestRedactor(t *testing.T) {
	var out bytes.Buffer
	r := &redactor{to: &out}
	r.hide("abc")
	r.hide("abcdef")
	r.hide("line-one\nline-two")
	r.hide(`quo"te`)
	for _, part := range []string{"x ab", "cdef y\n", "line-", "two\n", `{"k":"quo\"te"}`, "\n", "tail abc"} {
		fmt.Fprint(r, part)
	}
	r.Flush()
	want := "x " + removed + " y\n" + removed + "\n{\"k\":\"" + removed + "\"}\ntail " + removed + "\n"
	if out.String() != want {
		t.Errorf("got %q, want %q", out.String(), want)
	}
}

func TestKeysAreNotInErrors(t *testing.T) {
	if _, err := parseKeys([]byte(`{"A": "secret-value"`)); err == nil || strings.Contains(err.Error(), "secret-value") {
		t.Error(err)
	}
}
