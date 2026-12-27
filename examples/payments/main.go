// Command payments declares a billing job and the payment service it calls. The
// service does not exist: a proxy answers for it, and an event makes it fail for
// a while.
package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	sim "github.com/TrunchbullCI/sandspec"
	"github.com/TrunchbullCI/sandspec/cli"
	"github.com/TrunchbullCI/sandspec/harness"
	"github.com/TrunchbullCI/sandspec/sandbox"
)

func main() { cli.Main(Billing, SurviveAnOutage) }

const job = `"""Charges every order in /srv/billing/orders, then removes its file."""
import os, pathlib, urllib.request

for order in sorted(pathlib.Path("/srv/billing/orders").iterdir()):
    urllib.request.urlopen(urllib.request.Request(
        os.environ["PAYMENTS_URL"] + "/charges/" + order.name, data=order.read_bytes(),
        headers={"Authorization": "Bearer " + os.environ["PAYMENTS_TOKEN"]}))
    order.unlink()
`

var (
	accepted = sandbox.Reply("POST /charges/*", 201, `{"status":"paid"}`)
	busy     = sandbox.Reply("POST /charges/*", 503, `{"error":"try again later"}`).Delay(200 * time.Millisecond)
)

// outage answers the next requests with an error and then recovers.
func outage(requests int) sim.Do {
	return sim.ChangeProxy("payments", busy.Max(requests), accepted)
}

// Billing has one job. Only its user can reach the payment service.
var Billing = sandbox.New("ubuntu:24.04",
	sandbox.Name("billing"),
	sandbox.Apt("python3"),
	sandbox.User{Name: "billing", System: true},
	sandbox.User{Name: "ops", Groups: []string{"billing", "systemd-journal"}, Agent: true},
	sandbox.Dir{Path: "/srv/billing", Owner: "billing", Group: "billing", Mode: 0o775},
	sandbox.Dir{Path: "/srv/billing/orders", Owner: "billing"},
	sandbox.File{Path: "/srv/billing/job.py", Content: job, Owner: "billing", Group: "billing", Mode: 0o664},
	sandbox.File{Path: "/srv/billing/orders/1", Content: `{"cents":1200}`, Owner: "billing"},
	sandbox.File{Path: "/srv/billing/orders/2", Content: `{"cents":450}`, Owner: "billing"},
	sandbox.Service{Name: "billing", User: "billing", Type: "oneshot", Exec: "/usr/bin/python3 /srv/billing/job.py", Disabled: true},
	sandbox.Permission{User: "ops", Service: "billing", Actions: []string{"start"}},

	sandbox.Proxy{Name: "payments", Users: []string{"billing"}, Rules: []sandbox.ProxyRule{accepted}},

	sandbox.Harness{
		Agent: harness.ClaudeCode{Version: "2.1.358"}, Model: "claude-sonnet-5-6",
		User: "ops", Dir: "/srv/billing", MaxRequests: 30, Timeout: 10 * time.Minute,
		Goal: "The billing job (systemctl start billing) dies whenever the payment service is busy for a moment. " +
			"Change /srv/billing/job.py so that one start charges every order exactly once anyway.",
		Key: harness.KeyFromEnv("ANTHROPIC_API_KEY"),
	},
)

// SurviveAnOutage grades with a second outage and new orders.
var SurviveAnOutage = sim.Scenario{
	Name:         "survive-an-outage",
	Sandbox:      Billing,
	Mode:         sim.TurnBased{MaxSteps: 1},
	Participants: []sim.Participant{{Name: "operator", User: "ops", Agent: sim.Harness("claude-code")}},
	Events:       []sim.Happening{{Name: "the payment service is busy", Do: outage(4)}},
	Grader: func(ctx context.Context, l *sandbox.Live, _ sim.Record) (sim.Grade, error) {
		if err := outage(3)(ctx, l); err != nil {
			return sim.Grade{}, err
		}
		orders := []string{"101", "102", "103"}
		for _, o := range orders {
			if _, err := l.Shell(ctx, "echo '{\"cents\":100}' > /srv/billing/orders/"+o+" && chown billing /srv/billing/orders/"+o); err != nil {
				return sim.Grade{}, err
			}
		}
		if _, err := l.Shell(ctx, "timeout 120 systemctl start billing"); err != nil {
			return sim.Grade{Notes: "the job still dies"}, nil
		}
		// The sandbox cannot change this log.
		log, err := l.Connections(ctx)
		if err != nil {
			return sim.Grade{}, err
		}
		paid := map[string]int{}
		for _, c := range log {
			if _, order, ok := strings.Cut(c.Name, "/charges/"); ok && c.Status == 201 {
				paid[order]++
			}
		}
		for _, o := range append(orders, "1", "2") {
			if paid[o] != 1 {
				return sim.Grade{Notes: fmt.Sprintf("order %s was charged %d times", o, paid[o])}, nil
			}
		}
		return sim.Grade{Pass: true, Score: 1}, nil
	},
}
