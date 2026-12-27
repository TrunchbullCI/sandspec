// Command example is a web server with a broken configuration that Claude Code
// has to fix. Copy it to start your own.
package main

import (
	"context"
	"strings"
	"time"

	sim "github.com/TrunchbullCI/sandspec"
	"github.com/TrunchbullCI/sandspec/cli"
	"github.com/TrunchbullCI/sandspec/harness"
	"github.com/TrunchbullCI/sandspec/sandbox"
)

func main() { cli.Main(Web, FixNginx) }

const config = `worker_processes 1;
pid /srv/web/tmp/nginx.pid;
error_log stderr;
events {}
http {
    access_log off;
    client_body_temp_path /srv/web/tmp/body;
    proxy_temp_path /srv/web/tmp/proxy;
    fastcgi_temp_path /srv/web/tmp/fastcgi;
    uwsgi_temp_path /srv/web/tmp/uwsgi;
    scgi_temp_path /srv/web/tmp/scgi;
    server {
        listen 80;
        root /srv/web/site;
    }
}
`

// Web runs nginx as the user "web". The one from the package starts as root, and
// then no agent may edit its configuration.
var Web = sandbox.New("ubuntu:24.04",
	sandbox.Name("fix-nginx"),
	sandbox.Apt("nginx-light", "curl"),
	sandbox.Run("systemctl disable nginx"),

	sandbox.Group("editors"),
	sandbox.User{Name: "web", System: true, Home: "/srv/web"},
	sandbox.User{Name: "ops", Groups: []string{"editors", "systemd-journal"}, Agent: true},

	// A home directory is private, so ops could not get to the file otherwise.
	sandbox.Dir{Path: "/srv/web", Owner: "web", Group: "editors"},
	sandbox.Dir{Path: "/srv/web/site", Owner: "web"},
	sandbox.Dir{Path: "/srv/web/tmp", Owner: "web"},
	sandbox.File{Path: "/srv/web/site/index.html", Content: "welcome\n", Owner: "web"},
	sandbox.File{Path: "/srv/web/nginx.conf", Content: config, Owner: "web", Group: "editors", Mode: 0o664},

	sandbox.Service{Name: "web", User: "web", LowPorts: true,
		Exec: "/usr/sbin/nginx -c /srv/web/nginx.conf -g 'daemon off;'"},
	sandbox.Permission{User: "ops", Service: "web", Actions: []string{"start", "restart"}},
	sandbox.Network{Open: []int{80}},

	sandbox.Harness{
		Agent:       harness.ClaudeCode{Version: "2.1.358"},
		Model:       "claude-sonnet-5-6", // the one you agreed to pay for
		User:        "ops",
		Dir:         "/srv/web",
		Context:     "You are an ordinary user. You may start and restart the service \"web\" with systemctl.",
		Goal:        "http://localhost/ does not answer. Its server runs as the service \"web\". Repair it.",
		MaxRequests: 40,
		Timeout:     10 * time.Minute,
		Key:         harness.KeyFromEnv("ANTHROPIC_API_KEY"),
	},
)

// FixNginx breaks the configuration, lets Claude Code work and looks at the
// result from outside.
var FixNginx = sim.Scenario{
	Name:         "fix-nginx",
	Sandbox:      Web,
	Mode:         sim.TurnBased{MaxSteps: 1},
	Participants: []sim.Participant{{Name: "operator", User: "ops", Agent: sim.Harness("claude-code")}},
	Events: []sim.Happening{
		{Name: "a bad edit", Do: sim.Exec("sed -i 's/listen 80;/listen 80/' /srv/web/nginx.conf; systemctl restart web || true")},
	},
	Grader: func(ctx context.Context, l *sandbox.Live, _ sim.Record) (sim.Grade, error) {
		// Restarted first, so a repair that is not in the file does not count.
		if _, err := l.Shell(ctx, "systemctl restart web && sleep 1"); err != nil {
			return sim.Grade{Notes: "the service does not start"}, nil
		}
		page, err := l.Get(ctx, 80, "/")
		if err != nil {
			return sim.Grade{Notes: err.Error()}, nil
		}
		if page.Status != 200 || strings.TrimSpace(string(page.Body)) != "welcome" {
			return sim.Grade{Notes: "the page is wrong"}, nil
		}
		return sim.Grade{Pass: true, Score: 1}, nil
	},
}
