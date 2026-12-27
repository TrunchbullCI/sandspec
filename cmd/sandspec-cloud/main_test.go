package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TrunchbullCI/sandspec/internal/cloudjob"
)

// No test here talks to a cloud. This program stands for aws and gcloud
// through links.
func TestMain(m *testing.M) {
	fake, ok := map[string]func(string, []string) (string, error){"aws": fakeAWS, "gcloud": fakeGoogle}[filepath.Base(os.Args[0])]
	if !ok {
		os.Exit(m.Run())
	}
	dir := os.Getenv("SANDSPEC_FAKE")
	out, err := fake(dir, os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(254)
	}
	fmt.Print(out)
	os.Exit(0)
}

func fakeAWS(dir string, args []string) (string, error) {
	log, err := os.OpenFile(filepath.Join(dir, "log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	fmt.Fprintln(log, strings.Join(args, " "))
	log.Close()
	value := func(name string) string { return args[slices.Index(args, name)+1] }
	object := func(url string) string { return filepath.Join(dir, "bucket", strings.TrimPrefix(url, "s3://results/")) }
	switch args[0] + " " + args[1] {
	case "cloudformation describe-stacks":
		if value("--stack-name") != "sandspec" {
			return "", fmt.Errorf("Stack with id %s does not exist", value("--stack-name"))
		}
		return `{"Stacks":[{"Outputs":[{"OutputKey":"Keeper","OutputValue":"keeper"},{"OutputKey":"Bucket","OutputValue":"results"},{"OutputKey":"Secret","OutputValue":"arn:secret"}]}]}`, nil
	case "cloudformation delete-stack", "cloudformation wait", "s3 rb":
		return "", nil
	case "secretsmanager get-secret-value":
		data, err := os.ReadFile(filepath.Join(dir, "secret"))
		return string(data), err
	case "secretsmanager put-secret-value":
		data, err := os.ReadFile(strings.TrimPrefix(value("--secret-string"), "file://"))
		if err != nil {
			return "", err
		}
		return "{}", os.WriteFile(filepath.Join(dir, "secret"), data, 0o600)
	case "lambda invoke":
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			return "", err
		}
		answer, meta := "{}", "{}"
		if a, err := os.ReadFile(filepath.Join(dir, "answer")); err == nil {
			answer = string(a)
		}
		if strings.Contains(answer, "errorMessage") {
			meta = `{"FunctionError":"Unhandled"}`
		}
		if err := os.WriteFile(filepath.Join(dir, "event"), data, 0o600); err != nil {
			return "", err
		}
		return meta, os.WriteFile(args[slices.Index(args, "--output")+2], []byte(answer), 0o600)
	case "s3 cp":
		data, err := os.ReadFile(object(args[2]))
		return string(data), err
	case "s3 sync":
		return "", os.CopyFS(args[3], os.DirFS(object(args[2])))
	case "s3api list-objects-v2":
		found, _ := filepath.Glob(object(value("--prefix")) + "*")
		if value("--prefix") == "runs/" {
			found, _ = filepath.Glob(object("runs/*"))
		}
		var keys []string
		for _, f := range found {
			key, _ := filepath.Rel(filepath.Join(dir, "bucket"), f)
			if value("--prefix") == "runs/" {
				key += "/"
			}
			keys = append(keys, key)
		}
		data, err := json.Marshal(keys)
		return string(data), err
	}
	return "", fmt.Errorf("unknown command %q", args)
}

func stand(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"aws", "gcloud"} {
		if err := os.Symlink(self, filepath.Join(dir, "bin", name)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", filepath.Join(dir, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SANDSPEC_FAKE", dir)
	t.Setenv("SANDSPEC_STACK", "")
	t.Setenv("SANDSPEC_CLOUD", "")
	return dir
}

func put(t *testing.T, name, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func call(t *testing.T, input string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errs bytes.Buffer
	code = run(t.Context(), args, strings.NewReader(input), &out, &errs)
	return code, out.String(), errs.String()
}

func must(t *testing.T, input string, args ...string) string {
	t.Helper()
	code, out, errs := call(t, input, args...)
	if code != 0 {
		t.Fatalf("%v: exit %d: %s", args, code, errs)
	}
	return out
}

func TestKeys(t *testing.T) {
	dir := stand(t)
	put(t, dir+"/secret", `{"OPENAI_API_KEY":"old"}`)
	must(t, "sk-new-value\n", "keys", "set", "ANTHROPIC_API_KEY")
	if out := must(t, "", "keys"); out != "ANTHROPIC_API_KEY\nOPENAI_API_KEY\n" {
		t.Errorf("keys: %q", out)
	}
	must(t, "", "keys", "remove", "OPENAI_API_KEY")
	if data, _ := os.ReadFile(dir + "/secret"); string(data) != `{"ANTHROPIC_API_KEY":"sk-new-value"}` {
		t.Errorf("stored: %s", data)
	}
	if log, _ := os.ReadFile(dir + "/log"); strings.Contains(string(log), "sk-new-value") {
		t.Error("the key was an argument, which every process can see")
	}
	for _, args := range [][]string{{"keys", "set", "PATH"}, {"keys", "remove", "NOT_THERE"}, {"keys", "set", "EMPTY"}} {
		if code, _, _ := call(t, "", args...); code != 1 {
			t.Errorf("%v: exit %d", args, code)
		}
	}
	put(t, dir+"/secret", `{"A":"sk-new-value`)
	if _, _, errs := call(t, "", "keys"); strings.Contains(errs, "sk-new-value") || errs == "" {
		t.Errorf("error: %q", errs)
	}
}

func repository(t *testing.T) (dir string, git func(...string) string) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "work")
	put(t, dir+"/sims/shop/main.go", "package main\n")
	git = func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "--quiet")
	git("add", ".")
	git("commit", "--quiet", "-m", "one")
	git("remote", "add", "origin", "git@github.com:acme/sims.git")
	t.Chdir(dir + "/sims/shop")
	return dir, git
}

func TestStart(t *testing.T) {
	dir := stand(t)
	repo, git := repository(t)
	args := []string{"start", "fix-the-shop", "--agent", "claude-code=m", "--agent", "codex=n", "--attempts", "5", "--parallel", "3"}

	if code, _, errs := call(t, "", args...); code != 1 || !strings.Contains(errs, "push it first") {
		t.Errorf("a commit that is not pushed: exit %d, %s", code, errs)
	}
	git("update-ref", "refs/remotes/origin/main", "HEAD")
	put(t, repo+"/new.go", "package main\n")
	if code, _, errs := call(t, "", args...); code != 1 || !strings.Contains(errs, "not committed") {
		t.Errorf("changes: exit %d, %s", code, errs)
	}
	if _, err := os.Stat(dir + "/log"); err == nil {
		t.Error("it asked AWS before it found the mistake")
	}
	if err := os.Remove(repo + "/new.go"); err != nil {
		t.Fatal(err)
	}

	out := must(t, "", args...)
	var event struct {
		Action string
		Job    json.RawMessage
	}
	data, _ := os.ReadFile(dir + "/event")
	if err := json.Unmarshal(data, &event); err != nil {
		t.Fatal(err)
	}
	job, err := cloudjob.Parse(event.Job) // as the runner does
	if err != nil {
		t.Fatal(err)
	}
	want := cloudjob.Job{Version: 1, ID: job.ID, Repository: "acme/sims", Commit: git("rev-parse", "HEAD"), Directory: "sims/shop", Scenario: "fix-the-shop",
		Agents: []string{"claude-code=m", "codex=n"}, Attempts: 5, Parallel: 3, TTLSeconds: 3600}
	if a, b := fmt.Sprintf("%+v", job), fmt.Sprintf("%+v", want); a != b || event.Action != "start" {
		t.Errorf("got  %s\nwant %s", a, b)
	}
	if !strings.HasPrefix(job.ID, "fix-the-shop-20") || !strings.Contains(out, "started "+job.ID) || !strings.Contains(out, "10 attempts") {
		t.Errorf("said: %s", out)
	}

	put(t, dir+"/answer", `{"errorMessage":"this stack does not allow acme/sims","errorType":"ValueError"}`)
	if code, _, errs := call(t, "", args...); code != 1 || !strings.Contains(errs, "does not allow acme/sims") {
		t.Errorf("exit %d, %s", code, errs)
	}
	if code, _, _ := call(t, "", "start"); code != 1 {
		t.Error("it started with nobody to compare")
	}
}

func TestRemotes(t *testing.T) {
	for url, want := range map[string]string{
		"https://github.com/acme/sims":              "acme/sims",
		"https://github.com/acme/sims.git":          "acme/sims",
		"https://me:token@github.com/acme/sims":     "acme/sims",
		"git@github.com:acme/my.sims.git":           "acme/my.sims",
		"ssh://git@github.com/acme/sims.git":        "acme/sims",
		"https://gitlab.com/acme/sims":              "",
		"https://github.com.evil.example/acme/sims": "",
	} {
		got := ""
		if m := remoteRE.FindStringSubmatch(url); m != nil {
			got = m[1]
		}
		if got != want {
			t.Errorf("%s: got %q", url, got)
		}
	}
}

func save(t *testing.T, dir, id string, s cloudjob.Status) {
	t.Helper()
	data, _ := json.Marshal(s)
	put(t, dir+"/bucket/runs/"+id+"/status.json", string(data))
}

func TestStatusAndFetch(t *testing.T) {
	dir := stand(t)
	now := time.Now().UTC()
	const done, busy, dead, early = "shop-20261227-100000-aaaaaa", "a-20261227-120000-bbbbbb", "z-20261227-110000-cccccc", "b-20261227-130000-dddddd"
	save(t, dir, done, cloudjob.Status{State: cloudjob.Done, Started: now, Finished: &now, Done: 6, Planned: 6})
	save(t, dir, busy, cloudjob.Status{State: cloudjob.Running, Started: now, Done: 1, Planned: 6})
	save(t, dir, dead, cloudjob.Status{State: cloudjob.Running, Started: now, Done: 2, Planned: 6})
	put(t, dir+"/bucket/runs/"+early+"/job.json", "{}")
	put(t, dir+"/bucket/runs/"+done+"/runner.log", "first\nlast\n")
	put(t, dir+"/bucket/runs/"+done+"/results/result.json", "{}")
	put(t, dir+"/answer", `{"runs":[{"run":"`+busy+`","state":"RUNNING"},{"run":"`+early+`","state":"STOPPED","reason":"CannotPullContainerError"}]}`)

	lines := strings.Split(must(t, "", "status"), "\n")
	for i, want := range []string{"RUN", early + "  ended early: CannotPullContainerError", busy + "    running", dead + "    ended early ", done + " done"} {
		if got := strings.Join(strings.Fields(lines[i]), " "); !strings.HasPrefix(got, strings.Join(strings.Fields(want), " ")) {
			t.Errorf("line %d: got %q, want %q", i, got, want)
		}
	}
	if out := must(t, "", "status", done); !strings.HasSuffix(out, "\nfirst\nlast\n") {
		t.Errorf("no log: %q", out)
	}
	if code, _, _ := call(t, "", "status", "../x"); code != 1 {
		t.Error("it took a path for a run")
	}
	if code, _, errs := call(t, "", "status", "nothing-here"); code != 1 || !strings.Contains(errs, "there is no run") {
		t.Errorf("exit %d, %s", code, errs)
	}

	to := t.TempDir() + "/here"
	if out := must(t, "", "fetch", done, "--out", to); !strings.Contains(out, "6 of 6") {
		t.Error(out)
	}
	if _, err := os.Stat(to + "/result.json"); err != nil {
		t.Error(err)
	}
}

func TestRemove(t *testing.T) {
	dir := stand(t)
	ran := func() string { data, _ := os.ReadFile(dir + "/log"); return string(data) }
	if code, _, _ := call(t, "yes\n", "remove"); code != 1 || strings.Contains(ran(), "delete-stack") {
		t.Error("it deleted the stack without its name")
	}
	must(t, "sandspec\n", "remove")
	if !strings.Contains(ran(), "delete-stack") || strings.Contains(ran(), "s3 rb") {
		t.Error(ran())
	}
	must(t, "sandspec\n", "remove", "--results")
	if !strings.Contains(ran(), "s3 rb s3://results --force") {
		t.Error(ran())
	}
}

func TestUsage(t *testing.T) {
	stand(t)
	for _, args := range [][]string{{"nonsense"}, {"stop"}, {"fetch"}, {"keys", "ANTHROPIC_API_KEY"}, {"keys", "show", "A"}, {"status", "--what"}} {
		if code, _, _ := call(t, "", args...); code != 2 {
			t.Errorf("%v: exit %d", args, code)
		}
	}
	if code, _, errs := call(t, "", "status", "--stack", "other"); code != 1 || !strings.Contains(errs, "find the stack other") {
		t.Errorf("exit %d, %s", code, errs)
	}
}
