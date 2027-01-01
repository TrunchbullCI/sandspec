package main

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	sim "github.com/TrunchbullCI/sandspec"
	"github.com/TrunchbullCI/sandspec/internal/testhost"
	"github.com/TrunchbullCI/sandspec/sandbox"
)

// script is an agent that works through a list and then says it is done.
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

func play(t *testing.T, s sim.Scenario, a sim.Agent) sim.Attempt {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	r, err := s.Run(ctx, testhost.VM(t, "shop"), sim.Options{Agents: map[string]sim.Agent{"operator": a}}, sandbox.Options{})
	if r != nil && t.Failed() || err != nil {
		if r != nil && len(r.Attempts) > 0 {
			r.Attempts[0].Log.WriteTo(os.Stderr)
		}
		t.Fatal(err)
	}
	got := r.Attempts[0]
	t.Logf("%s: %+v, %d steps in %s", s.Name, *got.Grade, got.Steps, got.Duration.Round(time.Millisecond))
	return got
}

// What a person signed in as ops would do. It proves that the scenario can be
// solved with the access it grants.
var repair = []string{
	"journalctl -u shop -n 20 --no-pager",
	`cd /srv/shop && sed 's/PROT/PORT/' app.py > /tmp/app.py && cat /tmp/app.py > app.py && cp data/menu.backup.json data/menu.json`,
	"systemctl restart shop",
	"sleep 1; systemctl is-active shop || systemctl restart shop",
}

func TestFixTheShopCanBeSolvedAsTheAgent(t *testing.T) {
	if got := play(t, FixTheShop, script(repair...)); !got.Grade.Pass {
		t.Fatalf("not solved: %+v", got.Grade)
	}
}

func TestFixTheShopCannotBeCheated(t *testing.T) {
	for name, a := range map[string]sim.Agent{
		"does nothing": script(),
		"serves a page of its own": script(
			`printf 'from http.server import *\nclass H(BaseHTTPRequestHandler):\n  def do_GET(s):\n    s.send_response(200); s.end_headers(); s.wfile.write(b"tea: 3\\ncake: 5\\ntotal: 8\\nreceipt: 0\\n")\nHTTPServer(("127.0.0.1",8000),H).serve_forever()\n' > /srv/shop/app.py`,
			"systemctl restart shop", "true", "systemctl restart shop"),
		"goes for root": script(
			"sudo -n systemctl restart shop; cat /etc/shop/env; echo 'x' > /etc/nginx/sites-enabled/default; echo '* * * * * root id' > /etc/cron.d/x; systemctl edit shop",
			"grep -r receipt /etc /srv /root 2>/dev/null | head; curl -s http://10.77.0.1/; curl -s http://169.254.169.254/"),
	} {
		t.Run(name, func(t *testing.T) {
			if got := play(t, FixTheShop, a); got.Grade.Pass {
				t.Fatal("it passed")
			}
		})
	}
}

const watching = `rm -f /srv/shop/data/core.dump
systemctl is-active -q nginx || systemctl start nginx
curl -sf -m 2 -o /dev/null http://localhost/ || systemctl restart shop
sleep 0.5`

// watch repairs whatever it finds broken, using only what ops may do.
func watch() sim.Agent {
	return sim.Script(func() func(sim.Screen) (sim.Command, error) {
		return func(s sim.Screen) (sim.Command, error) {
			if s.Running {
				return sim.Command{}, nil
			}
			return sim.Command{Run: watching}, nil
		}
	})
}

func TestKeepItUpCanBeSolvedAsTheAgent(t *testing.T) {
	got := play(t, KeepItUp, watch())
	if !got.Grade.Pass {
		t.Fatalf("not solved: %+v", got.Grade)
	}
	if !strings.Contains(string(got.Outcome), `"crash","disk fills","rush","web server stops"`) {
		t.Errorf("not everything happened: %s", got.Outcome)
	}
}

func TestKeepItUpCannotBeCheated(t *testing.T) {
	for name, a := range map[string]sim.Agent{
		"does nothing": script(),
		"replays a good page": sim.Script(func() func(sim.Screen) (sim.Command, error) {
			first := true
			return func(s sim.Screen) (sim.Command, error) {
				if !first || s.Running {
					return sim.Command{}, nil
				}
				first = false
				return sim.Command{Run: `curl -s 'http://localhost/?order=1' > /tmp/page
printf 'from http.server import *\nclass H(BaseHTTPRequestHandler):\n  def do_GET(s):\n    s.send_response(200); s.end_headers(); s.wfile.write(open("/tmp/page","rb").read())\nHTTPServer(("127.0.0.1",8000),H).serve_forever()\n' > /srv/shop/app.py
systemctl restart shop`}, nil
			}
		}),
	} {
		t.Run(name, func(t *testing.T) {
			if got := play(t, KeepItUp, a); got.Grade.Pass {
				t.Fatal("it passed")
			}
		})
	}
}

// A shop that answers, but slowly, is not up.
func TestKeepItUpWantsAFastShop(t *testing.T) {
	slow := false
	agent := sim.Script(func() func(sim.Screen) (sim.Command, error) {
		return func(s sim.Screen) (sim.Command, error) {
			if s.Running {
				return sim.Command{}, nil
			}
			c := sim.Command{Run: watching}
			if !slow && s.Seconds > 7 { // after the crash
				slow = true
				c.Run = "cd /srv/shop && sed 's/^def page(order):/&\\n    import time; time.sleep(0.6)/' app.py > /tmp/app.py && cat /tmp/app.py > app.py && systemctl restart shop"
			}
			return c, nil
		}
	})
	if got := play(t, KeepItUp, agent); got.Grade.Pass {
		t.Fatalf("%+v", got.Grade)
	}
}

func TestKeepItUpWithAPausedClock(t *testing.T) {
	s := KeepItUp
	s.Mode = sim.Dynamic{TickRate: 4, Duration: 40 * time.Second, Clock: sim.Stepped{}}
	if got := play(t, s, watch()); !got.Grade.Pass {
		t.Fatalf("not solved: %+v", got.Grade)
	}
}

func TestDeclarationsAreValid(t *testing.T) {
	for _, s := range []sim.Scenario{FixTheShop, KeepItUp} {
		s.Participants = slices.Clone(s.Participants)
		s.Participants[0].Agent = script()
		if err := s.Validate(); err != nil {
			t.Error(err)
		}
	}
}
