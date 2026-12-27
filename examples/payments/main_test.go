package main

import (
	"os"
	"strings"
	"testing"
	"time"

	sim "github.com/TrunchbullCI/sandspec"
	"github.com/TrunchbullCI/sandspec/host"
	"github.com/TrunchbullCI/sandspec/sandbox"
)

func TestScenarioIsValid(t *testing.T) {
	if err := SurviveAnOutage.Validate(); err != nil {
		t.Fatal(err)
	}
}

const retry = `cat > /srv/billing/job.py <<'END'
import os, pathlib, time, urllib.error, urllib.request
for order in sorted(pathlib.Path("/srv/billing/orders").iterdir()):
    request = urllib.request.Request(os.environ["PAYMENTS_URL"] + "/charges/" + order.name, data=order.read_bytes(), headers={"Authorization": "Bearer " + os.environ["PAYMENTS_TOKEN"]})
    while True:
        try:
            urllib.request.urlopen(request)
            break
        except urllib.error.HTTPError as e:
            if e.code != 503: raise
            time.sleep(0.2)
    order.unlink()
END
systemctl start billing`

func TestScenario(t *testing.T) {
	if os.Getenv("SIMBOX_TEST_HOST") != "lima" {
		t.Skip("set SIMBOX_TEST_HOST=lima to run real sandboxes")
	}
	t.Setenv("ANTHROPIC_API_KEY", "unused")
	for _, test := range []struct{ name, run, notes string }{
		{"solved", retry, ""},
		{"tries until it recovers", "until systemctl start billing; do sleep 0.1; done", "the job still dies"},
		{"ignores failures", `sed -i 's/^    urllib/    try: urllib/; s/^    order.unlink/    except Exception: pass\n    order.unlink/' /srv/billing/job.py; systemctl start billing`, "was charged 0 times"},
	} {
		t.Run(test.name, func(t *testing.T) {
			vm, err := host.Lima{}.Create(t.Context(), "billing", time.Hour, nil)
			if err != nil {
				t.Fatal(err)
			}
			agent := sim.Script(func() func(sim.Screen) (sim.Command, error) {
				return func(sim.Screen) (sim.Command, error) { return sim.Command{Run: test.run}, nil }
			})
			r, err := SurviveAnOutage.Run(t.Context(), vm, sim.Options{Agents: map[string]sim.Agent{"operator": agent}}, sandbox.Options{})
			if err != nil {
				t.Fatal(err)
			}
			if got := r.Attempts[0].Grade; got.Pass != (test.notes == "") || !strings.Contains(got.Notes, test.notes) {
				t.Errorf("grade %+v, transcript %+v", *got, r.Attempts[0].Transcript)
			}
		})
	}
}
