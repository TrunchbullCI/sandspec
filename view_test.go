package sim

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TrunchbullCI/sandspec/internal/redact"
	"github.com/TrunchbullCI/sandspec/sandbox"
)

func TestViewMistakes(t *testing.T) {
	box := sandbox.New("ubuntu:24.04", sandbox.Network{Open: []int{80, 8080}})
	for name, c := range map[string]struct {
		views []View
		want  string
	}{
		"fine":         {[]View{{Name: "shop", Address: "http://localhost/"}, {Name: "admin", Address: "http://localhost:8080/a?b=c", Width: 400, Height: 900}}, ""},
		"no name":      {[]View{{Address: "http://localhost/"}}, "needs a name"},
		"same name":    {[]View{{Name: "a", Address: "http://localhost/"}, {Name: "a", Address: "http://localhost/b"}}, "needs a name of its own"},
		"path in name": {[]View{{Name: "../a", Address: "http://localhost/"}}, "needs a name"},
		"other host":   {[]View{{Name: "a", Address: "http://example.com/"}}, "http://localhost"},
		"local file":   {[]View{{Name: "a", Address: "file:///etc/passwd"}}, "http://localhost"},
		"closed port":  {[]View{{Name: "a", Address: "http://localhost:81/"}}, "port 81 is not in Network.Open"},
		"huge":         {[]View{{Name: "a", Address: "http://localhost/", Width: 100000}}, "from 100 to 2560"},
	} {
		s := Scenario{Name: "x", Sandbox: box, Views: c.views, Mode: TurnBased{MaxSteps: 1}}
		text := ""
		for _, err := range s.checkViews() {
			text += err.Error() + "\n"
		}
		if c.want == "" && text != "" || !strings.Contains(text, c.want) {
			t.Errorf("%s: %q, want %q", name, text, c.want)
		}
	}
}

// No browser starts for a sandbox that is paused, or without a view.
func TestNoFilm(t *testing.T) {
	t.Setenv("SIMBOX_CHROME", "/nowhere/chrome")
	view := []View{{Name: "a", Address: "http://localhost/"}}
	for want, s := range map[string]Scenario{
		"WallClock":     {Views: view, Mode: Dynamic{TickRate: 4, Duration: time.Second, Clock: Stepped{}}},
		"SIMBOX_CHROME": {Views: view, Mode: TurnBased{MaxSteps: 1}},
	} {
		f := newFilm(t.Context(), s)
		f.ready()
		f.start(t.Context(), nil)
		if r := f.developed(); r.Status != "failed" || !strings.Contains(r.Error, want) || len(r.Pictures) != 0 {
			t.Errorf("%s: %+v", want, r)
		}
	}
	f := newFilm(t.Context(), Scenario{Views: view, Mode: TurnBased{MaxSteps: 1}})
	f.ready()
	if r := f.developed(); r != nil {
		t.Errorf("play never began, and there is %+v", r)
	}
	none := newFilm(t.Context(), Scenario{Mode: TurnBased{MaxSteps: 1}})
	none.ready()
	none.start(t.Context(), nil)
	none.end()
	if none != nil || none.developed() != nil {
		t.Error("it films without a view")
	}
}

func TestRecordingFiles(t *testing.T) {
	a := full()
	began := a.scene.began
	one, two := []byte("RIFF one"), []byte("RIFF two")
	a.Recording = &Recording{Status: "truncated", Pictures: []Picture{
		{Time: began.Add(100 * time.Millisecond), View: "shop", Status: 200, Image: one, Width: 640, Height: 400},
		{Time: began.Add(time.Second), View: "shop", Detail: "refused " + hidden},
		{Time: began.Add(2 * time.Second), View: "shop", Status: 200, Image: one, Width: 640, Height: 400},
		{Time: began.Add(3 * time.Second), View: "shop", Status: 502, Image: two, Width: 640, Height: 400},
	}}
	a.clean(redact.New([]string{hidden}))
	f := testFolder(t, 1)
	broken := full()
	broken.Recording = &Recording{Status: "failed", Error: "no browser " + hidden}
	broken.clean(redact.New([]string{hidden}))
	for i, a := range []Attempt{a, broken} {
		if err := f.add(i, a); err != nil {
			t.Fatal(err)
		}
	}
	files := readAll(t, f.dir)
	lines := strings.Split(strings.TrimSpace(files["attempts/one/1/view.jsonl"]), "\n")
	if len(lines) != 4 {
		t.Fatalf("view.jsonl: %q", lines)
	}
	for i, want := range []string{
		`"at_ms":100,"view":"shop","state":"page","status":200,"detail":null,"image":{"path":"attempts/one/1/frames/`,
		`"at_ms":1000,"view":"shop","state":"no_answer","status":null,"detail":"refused [secret removed]","image":null}`,
		`"at_ms":2000,"view":"shop","state":"page"`,
		`"state":"page","status":502`,
	} {
		if !strings.Contains(lines[i], want) {
			t.Errorf("line %d is %s, want %s", i+1, lines[i], want)
		}
	}
	if images, _ := filepath.Glob(filepath.Join(f.dir, "attempts/one/1/frames/*.webp")); len(images) != 2 {
		t.Errorf("images: %q", images)
	}
	result := strings.Join(strings.Fields(files["result.json"]), " ")
	for _, want := range []string{
		`"recording": { "status": "truncated", "error": null, "pictures": 2, "bytes": 16 }`,
		`"recording": { "status": "failed", "error": "no browser [secret removed]", "pictures": 0, "bytes": 0 }`,
	} {
		if !strings.Contains(result, want) {
			t.Errorf("result.json lacks %s", want)
		}
	}
	if _, err := os.Stat(filepath.Join(f.dir, "attempts/two/1/view.jsonl")); err != nil {
		t.Error(err)
	}
}
