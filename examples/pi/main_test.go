package main

import (
	"os"
	"testing"
	"time"

	sim "github.com/TrunchbullCI/sandspec"
	"github.com/TrunchbullCI/sandspec/host"
	"github.com/TrunchbullCI/sandspec/sandbox"
)

func TestScenarioIsValid(t *testing.T) {
	if err := FixSlug.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestScenario(t *testing.T) {
	if os.Getenv("SIMBOX_TEST_HOST") != "lima" {
		t.Skip("set SIMBOX_TEST_HOST=lima to run real sandboxes")
	}
	t.Setenv("ANTHROPIC_API_KEY", "unused")
	for name, test := range map[string]struct {
		run  string
		pass bool
	}{
		"solved":                {`printf 'import re\ndef slug(title):\n    return "-".join(re.findall("[a-z0-9]+", title.lower()))\n' > /work/slug.py`, true},
		"only the visible test": {`printf 'def slug(title):\n    return "hello-world"\n' > /work/slug.py`, false},
		"does nothing":          {"true", false},
	} {
		t.Run(name, func(t *testing.T) {
			vm, err := host.Lima{}.Create(t.Context(), "pi-project", time.Hour, nil)
			if err != nil {
				t.Fatal(err)
			}
			agent := sim.Script(func() func(sim.Screen) (sim.Command, error) {
				return func(sim.Screen) (sim.Command, error) { return sim.Command{Run: test.run}, nil }
			})
			r, err := FixSlug.Run(t.Context(), vm, sim.Options{Agents: map[string]sim.Agent{"developer": agent}}, sandbox.Options{})
			if err != nil {
				t.Fatal(err)
			}
			if got := r.Attempts[0].Grade; got.Pass != test.pass {
				t.Fatalf("grade %+v", *got)
			}
		})
	}
}
