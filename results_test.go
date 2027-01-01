package sim

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TrunchbullCI/sandspec/backend"
	"github.com/TrunchbullCI/sandspec/harness"
	"github.com/TrunchbullCI/sandspec/host"
	"github.com/TrunchbullCI/sandspec/internal/redact"
	"github.com/TrunchbullCI/sandspec/internal/wire"
	"github.com/TrunchbullCI/sandspec/sandbox"
)

const hidden = "hunter2-very-secret"

// full is an attempt with the secret in every place that has text.
func full() Attempt {
	at := time.Now()
	message := json.RawMessage(`{"run":"echo ` + hidden + `"}`)
	grade := &Grade{Pass: true, Score: 1, Notes: "saw " + hidden}
	return Attempt{
		Number: 1, End: EndDone, Steps: 1, Grade: grade, Outcome: json.RawMessage(`{"checks":{"site":{"passed":3,"total":4,"left_out":2,"failure":"got ` + hidden + `"}}}`),
		Players: map[string]PlayerStats{"operator": {Left: hidden}},
		Harnesses: map[string]sandbox.HarnessResult{"codex": {
			Summary: harness.Summary{Text: hidden, Error: hidden, InputTokens: 10, OutputTokens: 2}, Requests: 3,
			Output: []byte(`{"text":"` + hidden + "\"}\n"), Stderr: []byte(hidden),
		}},
		Connections: []sandbox.Connection{{Connection: wire.Connection{Time: at, Protocol: "dns", Name: hidden + ".example.com", Reason: hidden}}},
		Transcript: []sandbox.RunEvent{
			{Time: at, Run: 1, User: "ops", Start: []string{"echo", hidden}},
			{Time: at, Run: 1, User: "ops", Out: "a hunter2-v"}, {Time: at, Run: 1, User: "ops", Err: "between"}, {Time: at, Run: 1, User: "ops", Out: "ery-secret b"},
			{Time: at, Run: 1, Exit: &backend.Exit{Reason: hidden}},
		},
		Log: &Log{Events: []Event{
			{Type: EventObserve, Player: "operator", Turn: 1, Observation: message}, {Type: EventAction, Player: "operator", Turn: 1, Action: message},
			{Type: EventStep, Actions: map[string]json.RawMessage{"operator": message}, Outcome: message}, {Type: EventLeave, Reason: hidden}, {Type: EventGrade, Grade: grade},
		}},
		scene: &scene{asked: at, began: at.Add(time.Second), ended: at.Add(3 * time.Second), stage: "grade", base: "ubuntu@sha256:0", arch: "arm64", transcript: true, connections: true, moments: []moment{
			{at: at, kind: "event", name: "broke " + hidden}, {at: at.Add(time.Second), kind: "start"},
			{at: at.Add(2 * time.Second), kind: "check", name: "site", detail: hidden},
			{at: at.Add(2 * time.Second), kind: "turn", name: "operator", turn: 1, asked: at.Add(time.Second), result: "acted"},
			{at: at.Add(3 * time.Second), kind: "end", detail: "done"}, {at: at.Add(3 * time.Second), kind: "grade", grade: grade},
		}},
	}
}

func testFolder(t *testing.T, attempts int) *folder {
	t.Helper()
	s := Scenario{
		Name: "seat", Version: "3", Mode: Dynamic{TickRate: 4, Duration: 2 * time.Second}, Goal: "The password is " + hidden,
		Sandbox: sandbox.New("ubuntu:24.04", sandbox.User{Name: "ops", Agent: true}, sandbox.Secret(hidden), sandbox.Harness{
			Agent: harness.Codex{Version: "1.2.3"}, Model: "gpt-6.2-sol", User: "ops", Key: harness.KeyValue("sk-1234567"),
		}),
		Participants: []Participant{{Name: "operator", User: "ops", Agent: Harness("codex")}},
		Events:       []Happening{{Name: "first"}, {Name: "later", At: time.Second}, {Name: "maybe", When: func(Progress) bool { return false }}},
		Checks:       []Check{{Name: "site"}},
	}
	f, err := newFolder(t.Context(), s, host.Fly{Memory: 4096}, []Contender{{}, {}}, []Scenario{s, s},
		&Comparison{Standings: []Standing{{Name: "one"}, {Name: "two"}}}, CompareOptions{Out: filepath.Join(t.TempDir(), "new"), Attempts: attempts})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func readAll(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(name string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(name)
		rel, _ := filepath.Rel(dir, name)
		files[filepath.ToSlash(rel)] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestNothingWrittenHasASecret(t *testing.T) {
	a := full()
	a.clean(redact.New([]string{hidden}))
	whole, err := json.Marshal([]any{a, a.Transcript, a.Connections, a.Log.Events})
	if err != nil || strings.Contains(string(whole), "hunter2") || strings.Contains(string(whole), "ery-secret") {
		t.Errorf("%v: %s", err, whole)
	}
	broken := full()
	broken.Grade, broken.Err = nil, errors.Join(context.Canceled, errors.New("it says "+hidden))
	broken.scene.moments = append(broken.scene.moments, moment{at: time.Now(), kind: "error", name: "grade", detail: broken.Err.Error()})
	broken.clean(redact.New([]string{hidden}))
	if !errors.Is(broken.Err, context.Canceled) {
		t.Error("the error lost what it was")
	}
	f := testFolder(t, 1)
	if err := errors.Join(f.add(0, a), f.add(1, broken)); err != nil {
		t.Fatal(err)
	}
	files := readAll(t, f.dir)
	if len(files) != 9 {
		t.Errorf("%d files", len(files))
	}
	for name, text := range files {
		if strings.Contains(text, "hunter2") || strings.Contains(text, "ery-secret") {
			t.Errorf("%s has the secret:\n%s", name, text)
		}
		if !strings.Contains(text, redact.Mark) {
			t.Errorf("%s had no secret to begin with", name)
		}
	}
}

// Only answers that did something are turns. In a dynamic scenario an agent is
// asked again after it has said that it is done.
func TestTurnsThatCount(t *testing.T) {
	var events []Event
	answer := func(player string, c Command) {
		action, _ := json.Marshal(c)
		events = append(events, Event{Type: EventObserve, Player: player}, Event{Type: EventAction, Player: player, Turn: len(events), Action: action})
	}
	for _, player := range []string{"a", "b"} {
		for _, c := range []Command{{Run: "true"}, {}, {Done: true}, {Done: true}, {Done: true}, {Run: "again"}, {Done: true}, {}, {Run: "last", Done: true}, {Done: true}} {
			answer(player, c)
		}
	}
	var s scene
	s.follow(events)
	if len(s.moments) != 10 {
		t.Errorf("%d turns, want 5 of each", len(s.moments))
	}
}

func TestResultFile(t *testing.T) {
	f := testFolder(t, 2)
	read := func() (d map[string]any) {
		data, err := os.ReadFile(filepath.Join(f.dir, "result.json"))
		if err == nil {
			err = json.Unmarshal(data, &d)
		}
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	if d := read(); d["finished_at"] != nil || len(d["attempts"].([]any)) != 0 {
		t.Errorf("before the first attempt: %v", d)
	}
	lost := Attempt{Number: 1, End: EndError, Err: errors.New("no machine"), scene: &scene{asked: time.Now(), stage: "host"}}
	two := full()
	two.Number = 2
	for _, err := range []error{f.add(1, lost), f.add(0, two), f.add(0, full())} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if read()["finished_at"] != nil {
		t.Error("it is finished with one attempt to go")
	}
	two.Harnesses = nil
	if err := f.add(1, two); err != nil {
		t.Fatal(err)
	}
	d := read()
	if d["finished_at"] == nil {
		t.Error("it is not finished")
	}
	at := func(path ...any) any {
		var v any = d
		for _, p := range path {
			switch p := p.(type) {
			case string:
				v = v.(map[string]any)[p]
			case int:
				v = v.([]any)[p]
			}
		}
		return v
	}
	for _, c := range []struct {
		want any
		path []any
	}{
		{"3", []any{"version", "label"}}, {"iad", []any{"host", "region"}}, {"shared-cpu-2x, 4096 MiB", []any{"host", "size"}}, {"arm64", []any{"host", "arch"}},
		{nil, []any{"simulation", "events", 0, "at_ms"}}, {1000.0, []any{"simulation", "events", 1, "at_ms"}}, {0.0, []any{"simulation", "events", 2, "at_ms"}},
		{250.0, []any{"simulation", "mode", "tick_ms"}}, {"wall", []any{"simulation", "mode", "clock"}},
		{"Codex, gpt-6.2-sol", []any{"agents", 0, "name"}}, {nil, []any{"agents", 0, "tools"}}, {200.0, []any{"agents", 0, "max_requests"}}, {nil, []any{"agents", 0, "max_turns"}},
		{"one", []any{"attempts", 0, "agent"}}, {2.0, []any{"attempts", 1, "number"}},
		{"passed", []any{"attempts", 0, "status"}}, {1000.0, []any{"attempts", 0, "setup_ms"}}, {2000.0, []any{"attempts", 0, "play_ms"}},
		{nil, []any{"attempts", 0, "usage", "cost_usd"}}, {nil, []any{"attempts", 0, "usage", "cost_source"}}, {3.0, []any{"attempts", 0, "usage", "requests"}},
		{false, []any{"attempts", 0, "agent_finished"}},
		{"error", []any{"attempts", 2, "status"}}, {"host", []any{"attempts", 2, "error", "stage"}}, {nil, []any{"attempts", 2, "grade"}}, {nil, []any{"attempts", 2, "setup_ms"}},
		{nil, []any{"attempts", 2, "usage"}}, {nil, []any{"attempts", 2, "files", "events"}}, {nil, []any{"attempts", 3, "files", "output"}},
		{4.0, []any{"attempts", 0, "checks", "site", "total"}}, {2.0, []any{"attempts", 0, "checks", "site", "left_out"}},
		{nil, []any{"attempts", 0, "recording"}}, {nil, []any{"attempts", 0, "files", "view"}},
	} {
		if got := at(c.path...); got != c.want {
			t.Errorf("%v is %v, want %v", c.path, got, c.want)
		}
	}
	events, _ := os.ReadFile(filepath.Join(f.dir, "attempts/one/1/events.jsonl"))
	if first, _, _ := strings.Cut(string(events), "\n"); !strings.Contains(first, `"at_ms":-1000,"type":"event"`) {
		t.Errorf("events.jsonl begins with %s", first)
	}
	transcript, _ := os.ReadFile(filepath.Join(f.dir, "attempts/one/1/transcript.jsonl"))
	if strings.Count(string(transcript), `"user":"ops"`) != strings.Count(string(transcript), "\n") {
		t.Errorf("a line does not say who ran it:\n%s", transcript)
	}
	if _, err := newFolder(t.Context(), Scenario{Sandbox: sandbox.New("x"), Participants: []Participant{{}}}, host.Fly{}, nil, nil, &Comparison{}, CompareOptions{Out: f.dir}); err == nil {
		t.Error("it writes into a folder that is in use")
	}
}

func TestFingerprint(t *testing.T) {
	dir := t.TempDir()
	put := func(name, text string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put("go.mod", "module example.com/m\n\ngo 1.27\n")
	put("main.go", "package main\n\nimport _ \"embed\"\n\n//go:embed data.txt\nvar data string\n\nfunc main() { println(data) }\n")
	put("data.txt", "one")
	put("main_test.go", "package main\n")
	t.Chdir(dir)
	of := func(lock string) string {
		t.Helper()
		sum, files, err := fingerprint(t.Context(), "example.com/m", []byte(lock))
		if err != nil || len(files) != 3 {
			t.Fatal(files, err)
		}
		return sum
	}
	first := of("a")
	put("main_test.go", "package main\n\n// other\n")
	put("notes.md", "not part of it")
	if of("a") != first {
		t.Error("a file that is not in the program changed it")
	}
	if of("b") == first {
		t.Error("the lock file does not count")
	}
	put("data.txt", "two")
	if of("a") == first {
		t.Error("an embedded file does not count")
	}
	if err := builtFromHere(t.Context(), "example.com/m"); err != nil && !strings.Contains(err.Error(), "not built from the source") {
		t.Error(err)
	}
}
