package redact

import (
	"encoding/json"
	"strings"
	"testing"
)

const secret = "p\"a<s>s\nwörd\\𝄞!"

func TestText(t *testing.T) {
	inner, _ := json.Marshal(map[string]string{"out": secret})
	middle, _ := json.Marshal(map[string]string{"line": string(inner)})
	outer, _ := json.Marshal(map[string]string{"line": string(middle)})
	python := `{"out": "p\"a<s>s\nw\u00f6rd\\\ud834\udd1e!"}`
	for name, text := range map[string]string{
		"plain": "x " + secret + " y", "json": string(inner), "nested": string(middle), "nested twice": string(outer), "python": python,
	} {
		r := New([]string{"short", secret})
		got := r.Text(text)
		if r.Count != 1 || !strings.Contains(got, Mark) || strings.Contains(got, "wörd") || strings.Contains(got, "rd") {
			t.Errorf("%s: %d in %s", name, r.Count, got)
		}
		if name != "plain" && !json.Valid([]byte(got)) {
			t.Errorf("%s: broken JSON %s", name, got)
		}
	}
}

func TestPiecesCutAnywhere(t *testing.T) {
	text := "one hunter2-long two hunter2-longhunter2-long three"
	want := "one " + Mark + " two " + Mark + Mark + " three"
	for i := range len(text) + 1 {
		for j := i; j <= len(text); j++ {
			a, b, c := text[:i], text[i:j], text[j:]
			r := New([]string{"hunter2-long"})
			r.Pieces([]*string{&a, &b, &c})
			if a+b+c != want || r.Count != 3 {
				t.Fatalf("cut at %d and %d: %q %q %q, %d", i, j, a, b, c, r.Count)
			}
		}
	}
}

func TestLongerSecretFirst(t *testing.T) {
	r := New([]string{"secret", "secret-and-more"})
	if got := r.Text("secret-and-more secret"); got != Mark+" "+Mark {
		t.Error(got)
	}
}

func TestSecretCutOffAtTheEnd(t *testing.T) {
	r := New([]string{"hunter2-long"})
	if got := r.Text("password: hunter2-lo"); got != "password: "+Mark {
		t.Error(got)
	}
	if got := New([]string{"hunter2-long"}).Text("a hunt"); got != "a hunt" {
		t.Error(got)
	}
	if got := New(nil).Text("nothing to hide"); got != "nothing to hide" {
		t.Error(got)
	}
}
