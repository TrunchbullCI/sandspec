package main

import (
	"testing"

	sim "github.com/TrunchbullCI/sandspec"
	"github.com/TrunchbullCI/sandspec/internal/testhost"
	"github.com/TrunchbullCI/sandspec/sandbox"
)

func script(commands ...string) sim.Agent {
	return sim.Script(func() func(sim.Screen) (sim.Command, error) {
		next := 0
		return func(sim.Screen) (sim.Command, error) {
			if next == len(commands) {
				return sim.Command{Done: true}, nil
			}
			next++
			return sim.Command{Run: commands[next-1]}, nil
		}
	})
}

func TestScenarioIsValid(t *testing.T) {
	if err := FixNginx.Validate(); err != nil {
		t.Fatal(err)
	}
}

// The agent's access has to be enough to solve the task, and doing nothing must
// not be.
func TestScenario(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "unused")
	for _, test := range []struct {
		name string
		pass bool
		a    sim.Agent
	}{
		{"solved", true, script("sed 's/listen 80$/listen 80;/' /srv/web/nginx.conf > /tmp/new && cat /tmp/new > /srv/web/nginx.conf", "systemctl restart web")},
		{"does nothing", false, script()},
	} {
		t.Run(test.name, func(t *testing.T) {
			vm := testhost.VM(t, "fix-nginx")
			s := FixNginx
			s.Mode = sim.TurnBased{MaxSteps: 5}
			r, err := s.Run(t.Context(), vm, sim.Options{Agents: map[string]sim.Agent{"operator": test.a}}, sandbox.Options{})
			if err != nil {
				t.Fatal(err)
			}
			if got := r.Attempts[0].Grade; got.Pass != test.pass {
				t.Fatalf("grade %+v", *got)
			}
		})
	}
}
