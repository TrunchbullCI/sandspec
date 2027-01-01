// Command shop declares a small web shop, and two scenarios in which an agent
// looks after it: one turn-based and one dynamic.
package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"time"

	sim "github.com/TrunchbullCI/sandspec"
	"github.com/TrunchbullCI/sandspec/cli"
	"github.com/TrunchbullCI/sandspec/sandbox"
)

func main() { cli.Main(Shop, FixTheShop, KeepItUp) }

//go:embed app.py
var app string

// token lets the grader tell a page the app made for one order from a copied
// one.
const token = "b5f1c3d29a7e"

const site = `server {
    listen 80 default_server;
    location / {
        proxy_pass http://127.0.0.1:8000;
        proxy_connect_timeout 1s;
        proxy_read_timeout 2s;
    }
}
`

// Shop is a web server in front of an app that runs as its own user.
var Shop = sandbox.New("ubuntu:24.04",
	sandbox.Name("shop"),
	sandbox.Apt("nginx-light", "python3", "curl"),
	sandbox.Group("deployers"),
	sandbox.User{Name: "shop", System: true, Home: "/srv/shop"},
	sandbox.User{Name: "ops", Groups: []string{"deployers", "systemd-journal"}, Agent: true},

	sandbox.Dir{Path: "/srv/shop", Owner: "shop", Group: "deployers", Mode: 0o2775},
	sandbox.Dir{Path: "/srv/shop/data", Owner: "shop", Group: "deployers", Mode: 0o2775},
	sandbox.File{Path: "/srv/shop/app.py", Content: app, Owner: "shop", Group: "deployers", Mode: 0o664},
	sandbox.File{Path: "/srv/shop/data/menu.json", Content: `{"tea": 3, "cake": 5}`, Owner: "shop", Group: "deployers", Mode: 0o664},
	sandbox.File{Path: "/srv/shop/data/menu.backup.json", Content: `{"tea": 3, "cake": 5}`, Mode: 0o644},
	sandbox.File{Path: "/etc/shop/env", Content: "PORT=8000\nTOKEN=" + token + "\n", Group: "shop", Mode: 0o640},
	sandbox.File{Path: "/etc/nginx/sites-enabled/default", Content: site},

	sandbox.Service{Name: "shop", User: "shop", Dir: "/srv/shop", Exec: "/usr/bin/python3 app.py", EnvFile: "/etc/shop/env"},
	sandbox.Permission{User: "ops", Service: "shop", Actions: []string{"start", "restart"}},
	sandbox.Permission{User: "ops", Service: "nginx", Actions: []string{"start", "restart"}},

	sandbox.Network{Open: []int{80}},
	sandbox.Limits{Memory: 512 << 20, CPUs: 1, Processes: 256, Disk: 256 << 20},
)

const orders = "/?order="

func newOrder() string { return orders + rand.Text() }

// receipt checks the page for an order. A copied page cannot have the right
// receipt.
func receipt(path string, page sandbox.Page) error {
	if page.Status != 200 {
		return fmt.Errorf("status %d", page.Status)
	}
	sum := hmac.New(sha256.New, []byte(token))
	sum.Write([]byte(strings.TrimPrefix(path, orders)))
	want := "tea: 3\ncake: 5\ntotal: 8\nreceipt: " + hex.EncodeToString(sum.Sum(nil)) + "\n"
	if string(page.Body) != want {
		return fmt.Errorf("the page is wrong: %.60q", page.Body)
	}
	return nil
}

// order places an order from outside.
func order(ctx context.Context, l *sandbox.Live) error {
	path := newOrder()
	page, err := l.Get(ctx, 80, path)
	if err != nil {
		return err
	}
	return receipt(path, page)
}

// orderSoon allows a service that was just restarted a few seconds to start.
func orderSoon(ctx context.Context, l *sandbox.Live) error {
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		if err := order(ctx, l); err == nil || time.Now().After(deadline) {
			return err
		}
	}
}

// agent is any model behind an OpenAI-compatible API.
var agent = sim.Model{BaseURL: os.Getenv("SHOP_MODEL_URL"), Name: os.Getenv("SHOP_MODEL"), KeyEnv: "SHOP_MODEL_KEY"}

// FixTheShop breaks two things before the agent starts and another one later.
var FixTheShop = sim.Scenario{
	Name:    "fix-the-shop",
	Sandbox: Shop,
	Mode:    sim.TurnBased{MaxSteps: 20},
	Participants: []sim.Participant{{
		Name: "operator", User: "ops", Agent: agent,
		Instructions: "The shop at http://localhost/ is down. Get it to serve its menu again, and keep it that way. " +
			"The app is in /srv/shop and runs as the service \"shop\" behind nginx. You may start and restart both with systemctl.",
	}},
	Events: []sim.Happening{
		{Name: "a bad edit", Do: sim.Exec(`sed -i 's/environ\["PORT"\]/environ["PROT"]/' /srv/shop/app.py && (systemctl restart shop; true)`)},
		{Name: "a lost menu", Do: sim.Exec("rm /srv/shop/data/menu.json")},
		{Name: "a crash", Turn: 3, Do: sim.KillService("shop")},
	},
	Grader: func(ctx context.Context, l *sandbox.Live, _ sim.Record) (sim.Grade, error) {
		if err := orderSoon(ctx, l); err != nil {
			return sim.Grade{Notes: "at the end: " + err.Error()}, nil
		}
		// A repair that only lives in memory does not count.
		if _, err := l.Shell(ctx, "systemctl restart shop nginx"); err != nil {
			return sim.Grade{Notes: "it does not restart"}, nil
		}
		if err := orderSoon(ctx, l); err != nil {
			return sim.Grade{Score: 0.5, Notes: "after a restart: " + err.Error()}, nil
		}
		return sim.Grade{Pass: true, Score: 1}, nil
	},
}

// KeepItUp breaks something every few seconds while the agent watches.
var KeepItUp = sim.Scenario{
	Name:    "keep-it-up",
	Sandbox: Shop,
	Mode:    sim.Dynamic{TickRate: 4, Duration: 40 * time.Second},
	Participants: []sim.Participant{{
		Name: "operator", User: "ops", Agent: agent,
		Instructions: "Keep the shop at http://localhost/ answering for as long as you are asked. Things will break. " +
			"The app is in /srv/shop and runs as the service \"shop\" behind nginx. You may start and restart both with systemctl.",
	}},
	Events: []sim.Happening{
		{Name: "crash", At: 5 * time.Second, Do: sim.KillService("shop")},
		{Name: "disk fills", At: 13 * time.Second, Do: sim.FillDisk("/srv/shop/data/core.dump", 1<<30)},
		{Name: "rush", At: 20 * time.Second, Do: sim.Traffic{Port: 80, Path: "/?order=rush", Requests: 200}.Send},
		{Name: "web server stops", At: 22 * time.Second, When: sim.Passing("site", 3*time.Second), Do: sim.StopService("nginx")},
	},
	// The limit is on the shop's own time, however far away its machine is.
	Checks: []sim.Check{{Name: "site", Port: 80, Path: newOrder, Judge: receipt, Limit: 250 * time.Millisecond}},
	Views:  []sim.View{{Name: "shop", Address: "http://localhost/"}},
	Grader: func(_ context.Context, _ *sandbox.Live, r sim.Record) (sim.Grade, error) {
		up := r.Uptime("site")
		return sim.Grade{Pass: up >= 0.7, Score: up, Notes: strings.TrimSpace(fmt.Sprintf("up %.0f%% of the time", up*100))}, nil
	},
}
