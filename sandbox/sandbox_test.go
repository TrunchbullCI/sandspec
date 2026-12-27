package sandbox

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TrunchbullCI/sandspec/harness"
	"github.com/TrunchbullCI/sandspec/internal/wire"
)

var agent = User{Name: "ops", Agent: true, Groups: []string{"team"}}

func base(items ...Item) *Sandbox {
	return New("ubuntu:24.04", Group("team"), agent, User{Name: "shop", System: true}, Items(items))
}

func coder(change ...func(*Harness)) Harness {
	h := Harness{Agent: harness.Codex{Version: "1.2.3"}, User: "ops", Dir: "/srv", Goal: "x", Key: harness.KeyValue("k")}
	for _, c := range change {
		c(&h)
	}
	return h
}

func proxied(change ...func(*Proxy)) Proxy {
	p := Proxy{Name: "github", Upstream: "https://api.example.com", Users: []string{"ops"}, Rules: []ProxyRule{Allow("GET /repos/*")}, Key: harness.KeyValue("sk-secret")}
	for _, c := range change {
		c(&p)
	}
	return p
}

func TestCheckFindsMistakes(t *testing.T) {
	for name, c := range map[string]struct {
		s    *Sandbox
		want string
	}{
		"missing user":          {base(Service{Name: "a", User: "nobody2", Exec: "/bin/a"}), `there is no user "nobody2"`},
		"missing group":         {base(File{Path: "/srv/a", Group: "nope"}), `there is no group "nope"`},
		"relative path":         {base(File{Path: "srv/a"}), "must be absolute"},
		"managed path":          {base(File{Path: "/etc/resolv.conf"}), "managed by the sandbox"},
		"same path twice":       {base(File{Path: "/srv/a"}, Dir{Path: "/srv/a"}), "declared twice"},
		"relative exec":         {base(Service{Name: "a", Exec: "nginx"}), "absolute path"},
		"unknown dependency":    {base(Service{Name: "a", Exec: "/bin/a", After: []string{"b"}}), `there is no service "b"`},
		"timer without service": {base(Timer{Name: "a", Every: time.Hour}), "no Service with that name"},
		"pip without place":     {base(Pip("x")), "Into(dir)"},
		"pip without user":      {base(Pip("x").Into("/srv/v")), "As(user)"},
		"option as package":     {base(Apt("-o=x")), "not a package name"},
		"two networks":          {base(Network{}, Network{}), "declared 2 times"},
		"url as domain":         {base(Network{Allow: []Destination{Domain("https://a.com/x", 443)}}), "not a domain"},
		"bad address":           {base(Network{Allow: []Destination{Address("1.2.3")}}), "not an address"},
		"agent sudo":            {New("ubuntu:24.04", Apt("sudo"), User{Name: "a", Agent: true, Sudo: []string{"/bin/true"}}), "cannot have Sudo"},
		"agent in sudo group":   {New("ubuntu:24.04", User{Name: "a", Agent: true, Groups: []string{"sudo"}}), "amounts to root"},
		"agent in docker group": {New("ubuntu:24.04", Group("docker"), User{Name: "a", Agent: true, Groups: []string{"docker"}}), "amounts to root"},
		"agent is root":         {New("ubuntu:24.04", User{Name: "root", Agent: true}), "never runs as root"},
		"root service, agent's program": {base(
			Dir{Path: "/srv/app", Owner: "root", Group: "team", Mode: 0o775},
			Service{Name: "a", Exec: "/usr/bin/python3 /srv/app/run.py"}), "runs as root and uses /srv/app/run.py"},
		"root service, agent's settings": {base(
			File{Path: "/etc/a/env", Group: "team", Mode: 0o664},
			Service{Name: "a", Exec: "/bin/a", EnvFile: "/etc/a/env"}), "runs as root and uses /etc/a/env"},
		"root service, agent's home": {base(Service{Name: "a", Exec: "/home/ops/run"}), "runs as root"},
		"permission for a person":    {base(Permission{User: "shop", Service: "a", Actions: []string{"restart"}}), "not a User with Agent set"},
		"unknown action":             {base(Permission{User: "ops", Service: "a", Actions: []string{"edit"}}), "not start, stop"},
		"harness as a person": {base(Harness{Agent: harness.Codex{Version: "1.2.3"}, User: "shop", Dir: "/srv", Goal: "x", Key: harness.KeyValue("k")}),
			"User with Agent set"},
		"harness without key":    {base(Harness{Agent: harness.Codex{Version: "1.2.3"}, User: "ops", Dir: "/srv", Goal: "x"}), "needs a Key"},
		"harness, loose version": {base(Harness{Agent: harness.Codex{Version: "latest"}, Model: "m", User: "ops", Dir: "/srv", Goal: "x", Key: harness.KeyValue("k")}), "exact Version"},
		"codex with turns":       {base(Harness{Agent: harness.Codex{Version: "1.2.3"}, Model: "m", User: "ops", Dir: "/srv", Goal: "x", MaxTurns: 3, Key: harness.KeyValue("k")}), "no turn limit"},
		"pi without provider":    {base(Harness{Agent: harness.Pi{Version: "1.2.3"}, Model: "claude-sonnet-5-6", User: "ops", Dir: "/srv", Goal: "x", Key: harness.KeyValue("k")}), "must start with its provider"},
		"harness without model":  {base(coder()), "needs a Model"},
		"model that changes":     {base(coder(func(h *Harness) { h.Agent, h.Model = harness.ClaudeCode{Version: "2.1.358"}, "opus" })), "changes over time"},
		"harness cut off from its model": {base(coder(func(h *Harness) { h.Model, h.Rules = "m", []ProxyRule{Deny("/v1/*")} })),
			"Deny /v1/* refuses POST /v1/responses"},
		"proxy without rules":       {base(proxied(func(p *Proxy) { p.Rules = nil })), "Rules allow or answer nothing"},
		"proxy that only denies":    {base(proxied(func(p *Proxy) { p.Rules = []ProxyRule{Deny("/a")} })), "Rules allow or answer nothing"},
		"proxy, bad rule":           {base(proxied(func(p *Proxy) { p.Rules = []ProxyRule{Allow("get /a")} })), "is not a rule"},
		"proxy, dots in a rule":     {base(proxied(func(p *Proxy) { p.Rules = []ProxyRule{Allow("/a/../b")} })), "is not a rule"},
		"proxy, half a wildcard":    {base(proxied(func(p *Proxy) { p.Rules = []ProxyRule{Allow("/a*")} })), "whole part"},
		"proxy, limit on Deny":      {base(proxied(func(p *Proxy) { p.Rules = append(p.Rules, Deny("/a").Max(2)) })), "Max is for Allow and Reply"},
		"proxy, limit of nothing":   {base(proxied(func(p *Proxy) { p.Rules = []ProxyRule{Allow("/a").Max(0)} })), "at least 1"},
		"reply without a status":    {base(proxied(func(p *Proxy) { p.Rules = []ProxyRule{Reply("/a", 0, "")} })), "not a status"},
		"delay on Deny":             {base(proxied(func(p *Proxy) { p.Rules = append(p.Rules, Deny("/a").Delay(1)) })), "Delay is for Allow and Reply"},
		"allow without upstream":    {base(proxied(func(p *Proxy) { p.Upstream = "" })), "Allow needs an Upstream"},
		"proxy, bad upstream":       {base(proxied(func(p *Proxy) { p.Upstream = "api.example.com" })), "is not a web address"},
		"proxy for nobody":          {base(proxied(func(p *Proxy) { p.Users = nil })), "list the Users"},
		"proxy for a stranger":      {base(proxied(func(p *Proxy) { p.Users = []string{"eve"} })), `there is no user "eve"`},
		"two proxies with one name": {base(proxied(), proxied()), "used twice"},
		"proxy named like a harness": {base(coder(func(h *Harness) { h.Model = "m" }), proxied(func(p *Proxy) { p.Name = "codex" })),
			"used twice"},
		"proxy, bad name":        {base(proxied(func(p *Proxy) { p.Name = "Git Hub" })), "lowercase letter"},
		"proxy, variable in use": {base(proxied(), Env{"GITHUB_TOKEN": "x"}), "which Env declares too"},
	} {
		t.Run(name, func(t *testing.T) {
			err := c.s.Check()
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want an error with %q", err, c.want)
			}
		})
	}
}

func TestCheckListsEveryMistake(t *testing.T) {
	err := base(File{Path: "x"}, Service{Name: "a", Exec: "b", User: "c"}).Check()
	if n := strings.Count(err.Error(), "\n") + 1; n != 3 {
		t.Fatalf("got %d mistakes, want 3: %v", n, err)
	}
}

func compiled(t *testing.T, s *Sandbox, lock lockSet) *wire.Plan {
	t.Helper()
	p, err := s.spec.compile("arm64", lock)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func position(p *wire.Plan, label string) int {
	n := 0
	for _, st := range p.Stages {
		for _, step := range st.Steps {
			if strings.HasPrefix(step.Label, label) {
				return n
			}
			n++
		}
	}
	return -1
}

func TestOrderDoesNotDependOnTheDeclaration(t *testing.T) {
	items := []Item{
		Run("true"), Service{Name: "a", User: "shop", Exec: "/bin/a"}, File{Path: "/srv/f", Owner: "shop"},
		Pip("x").Into("/srv/v").As("shop"), Dir{Path: "/srv/d", Owner: "shop"}, Apt("nginx"),
	}
	want := []string{"install ", "group team", "user shop", "directory /srv/d", "pip install", "write /srv/f", "write /etc/systemd/system/a.service", "run true", "enable services"}
	for range 2 {
		p := compiled(t, base(items...), nil)
		last := -1
		for _, label := range want {
			at := position(p, label)
			if at <= last {
				t.Fatalf("%q is at %d, after %d", label, at, last)
			}
			last = at
		}
		slices.Reverse(items)
	}
}

func TestOnlyWhatChangedIsBuiltAgain(t *testing.T) {
	requests := func(s *Sandbox) (r []string) {
		for _, st := range compiled(t, s, nil).Stages {
			r = append(r, st.Request)
		}
		return r
	}
	a := requests(base(Apt("nginx"), File{Path: "/srv/f", Content: "1"}))
	b := requests(base(Apt("nginx"), File{Path: "/srv/f", Content: "2"}))
	c := requests(base(Apt("nginx", "curl"), File{Path: "/srv/f", Content: "1"}))
	if a[0] != b[0] || a[1] != b[1] || a[2] == b[2] {
		t.Error("editing a file must only change the last layer")
	}
	if a[0] == c[0] {
		t.Error("another package must change the first layer")
	}
}

func TestLockPinsVersionsUntilTheRequestChanges(t *testing.T) {
	file := filepath.Join(t.TempDir(), "lock.json")
	s := base(Apt("nginx"), Pip("flask").Into("/srv/v").As("shop"), LockFile(file))
	records := map[string]string{"apt": "nginx=1.24\nlibc6=2.39", "pip:/srv/v": "Flask==3.1.0\nclick==8.1.8"}
	if err := s.spec.writeLock("arm64", "index.docker.io/library/ubuntu@sha256:abc", records); err != nil {
		t.Fatal(err)
	}
	locks, err := readLock(file)
	if err != nil {
		t.Fatal(err)
	}
	p := compiled(t, s, locks["arm64"])
	text, _ := json.Marshal(p)
	for _, want := range []string{"'libc6=2.39'", "--no-deps 'Flask==3.1.0' 'click==8.1.8'", "ubuntu@sha256:abc"} {
		if !strings.Contains(string(text), want) {
			t.Errorf("the plan does not use %s", want)
		}
	}
	changed := base(Apt("nginx", "curl"), Pip("flask").Into("/srv/v").As("shop"), LockFile(file))
	text, _ = json.Marshal(compiled(t, changed, locks["arm64"]))
	if strings.Contains(string(text), "libc6=2.39") || !strings.Contains(string(text), "Flask==3.1.0") {
		t.Error("only the changed request should be resolved again")
	}
	if len(locks["amd64"]) != 0 {
		t.Error("another architecture must have its own entries")
	}
}

func TestServiceUnit(t *testing.T) {
	got := Service{
		Name: "web", Exec: "/bin/web --x", User: "shop", Env: map[string]string{"A": `50% "q"`}, After: []string{"db", "network.target"},
		Restart: "always", LowPorts: true, Limits: Limits{Memory: 1 << 20, CPUs: 0.5},
	}.unit()
	for _, want := range []string{
		"After=db.service network.target\n", "User=shop\n", `Environment="A=50%% \"q\""` + "\n", "NoNewPrivileges=yes\n",
		"AmbientCapabilities=CAP_NET_BIND_SERVICE\n", "MemoryMax=1048576\n", "CPUQuota=50%\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the unit lacks %q:\n%s", want, got)
		}
	}
}

func TestKeyIsNotInThePlan(t *testing.T) {
	s := base(Harness{Agent: harness.ClaudeCode{Version: "2.1.358"}, Model: "m", User: "ops", Dir: "/srv", Goal: "x", Key: harness.KeyValue("sk-secret")}, proxied())
	text, _ := json.Marshal(compiled(t, s, nil))
	if strings.Contains(string(text), "sk-secret") {
		t.Fatal("the key is in the plan")
	}
}

func TestWithLeavesTheOriginalAlone(t *testing.T) {
	a := base(Env{"A": "1"})
	b := a.With(Env{"A": "2"}, File{Path: "/srv/x"})
	if a.spec.env["A"] != "1" || len(a.spec.files) != 0 || b.spec.env["A"] != "2" || !reflect.DeepEqual(a.spec.users, b.spec.users) {
		t.Fatal("With changed the sandbox it was called on")
	}
}

func TestReplyNeedsNoUpstream(t *testing.T) {
	s := base(proxied(func(p *Proxy) {
		p.Upstream, p.Rules = "", []ProxyRule{Reply("GET /now", 200, "noon").Delay(time.Second).Max(2)}
	}))
	want := []wire.Rule{{Method: "GET", Path: "/now", Status: 200, Body: "noon", Delay: time.Second, Requests: 2}}
	if got := compiled(t, s, nil).Proxies[0].Rules; !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v", got)
	}
}

func TestProxiesInThePlan(t *testing.T) {
	s := base(
		coder(func(h *Harness) {
			h.Model, h.OtherModels, h.Rules = "m", []string{"small"}, []ProxyRule{Allow("POST /v1/responses").Max(9), Deny("/v1/models")}
		}),
		proxied(), Service{Name: "bot", User: "ops", Exec: "/bin/bot"}, Service{Name: "web", User: "shop", Exec: "/bin/web"},
	)
	p := compiled(t, s, nil)
	want := []wire.Proxy{{
		Name: "codex", Port: 8100, Upstream: "https://api.openai.com", Header: "Authorization", Prefix: "Bearer ", Requests: 200, Models: []string{"m", "small"},
		Rules: []wire.Rule{
			{Method: "POST", Path: "/v1/responses"}, {Method: "POST", Path: "/v1/responses/compact"}, {Method: "GET", Path: "/v1/models"},
			{Method: "POST", Path: "/v1/responses", Requests: 9}, {Path: "/v1/models", Deny: true},
		},
	}, {
		Name: "github", Port: 8101, Upstream: "https://api.example.com", Header: "Authorization", Prefix: "Bearer ", Requests: 200, Users: []string{"ops"},
		Rules: []wire.Rule{{Method: "GET", Path: "/repos/*"}},
	}}
	if !reflect.DeepEqual(p.Proxies, want) {
		t.Errorf("got  %+v\nwant %+v", p.Proxies, want)
	}
	text, _ := json.Marshal(p)
	if strings.Contains(string(text), "sk-secret") {
		t.Error("the key is in the plan")
	}
	for _, st := range p.Stages[2].Steps {
		if f := st.File; f != nil && strings.HasSuffix(f.Path, ".service") {
			if has := strings.Contains(string(f.Data), "EnvironmentFile=/run/proxy/ops.env\n"); has != strings.HasSuffix(f.Path, "bot.service") {
				t.Errorf("%s reads the variables of ops: %v", f.Path, has)
			}
		}
	}
}

type leaky struct{ harness.Codex }

func (l leaky) Configure(j harness.Job) (harness.Config, error) {
	c, err := l.Codex.Configure(j)
	c.Args = append(c.Args, "--key="+harness.Placeholder)
	return c, err
}

func TestTokenStaysOffCommandLines(t *testing.T) {
	err := base(coder(func(h *Harness) { h.Agent, h.Model = leaky{harness.Codex{Version: "1.2.3"}}, "m" })).Check()
	if err == nil || !strings.Contains(err.Error(), "belongs in Env") {
		t.Errorf("got %v", err)
	}
}
