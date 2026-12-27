package e2e

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TrunchbullCI/sandspec/harness"
	"github.com/TrunchbullCI/sandspec/sandbox"
)

// scripted is a harness that runs a shell script with its token in KEY.
type scripted struct {
	harness.Codex
	script string
}

func (s scripted) Configure(harness.Job) (harness.Config, error) {
	return harness.Config{Args: []string{"/bin/bash", "-c", s.script}, Env: map[string]string{"KEY": harness.Placeholder}}, nil
}

// asUser runs a script as a user and returns what it printed.
func asUser(t *testing.T, l *sandbox.Live, user, script string) string {
	t.Helper()
	r, err := l.Run(t.Context(), sandbox.Cmd{User: user, Shell: script})
	if err != nil {
		t.Fatal(err)
	}
	// A refusal ends its own line and the scripts add another.
	return strings.ReplaceAll(strings.TrimSpace(string(r.Stdout)+string(r.Stderr)), "\n\n", "\n")
}

func ok(w http.ResponseWriter, _ int, _ string) { fmt.Fprint(w, "ok") }

const model = "http://10.77.0.1:8100"

// call posts to the harness's proxy with a token, naming a model.
func call(token, name, path string) string {
	return fmt.Sprintf(`curl -s -m 5 -H "Authorization: Bearer %s" -d '{"model":"%s"}' %s%s; echo; `, token, name, model, path)
}

func TestHarnessKeyWorksForItsRunOnly(t *testing.T) {
	s := newStub(t, ok)
	script := "umask 077; cd /work; echo $KEY > token; (" +
		call("$KEY", "gpt-stub", "/v1/responses") + call("$KEY", "gpt-large", "/v1/responses") + call("$KEY", "gpt-stub", "/v1/files") +
		call("wrong", "gpt-stub", "/v1/responses") + ") > first; touch ready; until [ -e go ]; do sleep 0.1; done; (" +
		call("$KEY", "gpt-stub", "/v1/responses") + ") > second"
	l := up(t, desk(sandbox.Apt("curl"), sandbox.User{Name: "eve", Agent: true}, sandbox.Network{Allow: []sandbox.Destination{sandbox.Domain("example.com", 80)}}, sandbox.Harness{
		Agent: scripted{harness.Codex{Version: codexVersion}, script}, User: "dev", Dir: "/work", Upstream: s.url,
		Goal: "x", Model: "gpt-stub", Timeout: time.Minute, Key: harness.KeyValue(fakeKey),
	}))
	const refused = "this needs a token that works for codex now"
	plain := "curl -s -m 5 -d '{\"model\":\"gpt-stub\"}' " + model + "/v1/responses"
	for user, script := range map[string]string{"dev": plain, "eve": plain, "root": plain, "": call(harness.Placeholder, "gpt-stub", "/v1/responses")} {
		if got := asUser(t, l, user, script); got != refused {
			t.Errorf("before the run %q got %q", user, got)
		}
	}
	if n := len(s.all()); n != 0 {
		t.Fatalf("%d requests reached the provider before the run", n)
	}
	type outcome struct {
		r   sandbox.HarnessResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		r, err := l.RunHarness(t.Context(), "", nil)
		done <- outcome{r, err}
	}()
	asUser(t, l, "", "for i in $(seq 300); do [ -e /work/ready ] && break; sleep 0.1; done")
	if got := asUser(t, l, "", "cat /work/first"); got != "ok\nthe model \"gpt-large\" is not declared\nno rule allows it\n"+refused {
		t.Errorf("during the run the harness got %q", got)
	}
	if got := asUser(t, l, "eve", plain); got != refused {
		t.Errorf("during the run eve got %q", got)
	}
	if got := asUser(t, l, "eve", "cat /proc/[0-9]*/environ /work/token 2>/dev/null | tr '\\0' '\\n' | grep -c KEY=; ps axww -o args | grep -c \"$(cat /work/token 2>/dev/null || echo no-token-here)\" >/dev/null; true"); got != "0" {
		t.Errorf("eve can read the token: %q", got)
	}
	token := asUser(t, l, "", "cat /work/token")
	if got := asUser(t, l, "", "ps axww -o args | grep -v grep | grep -c "+token[:12]+"; true"); got != "0" {
		t.Errorf("the token is on a command line: %q", got)
	}
	// Cutting the network leaves the harness its model.
	if err := l.Cut(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := asUser(t, l, "dev", "curl -s -m 3 http://example.com/ >/dev/null; echo $?"); got == "0" {
		t.Error("the network is not cut")
	}
	asUser(t, l, "", "touch /work/go")
	o := <-done
	if o.err != nil || o.r.Requests != 2 {
		t.Errorf("%d requests, %v", o.r.Requests, o.err)
	}
	if got := asUser(t, l, "", "cat /work/second"); got != "ok" {
		t.Errorf("after the cut the harness got %q", got)
	}
	if got := asUser(t, l, "dev", call(token, "gpt-stub", "/v1/responses")); got != refused {
		t.Errorf("after the run its token got %q", got)
	}
	if n := len(s.all()); n != 2 {
		t.Errorf("%d requests reached the provider, want 2", n)
	}
	for _, q := range s.all() {
		if q.key != "Bearer "+fakeKey {
			t.Errorf("the provider got %q", q.key)
		}
	}
}

// A scenario can take the model away, and an author can limit it.
func TestHarnessRules(t *testing.T) {
	s := newStub(t, ok)
	one := call("$KEY", "gpt-stub", "/v1/responses")
	l := up(t, desk(sandbox.Apt("curl"), sandbox.Harness{
		Agent: scripted{harness.Codex{Version: codexVersion}, one + one + one}, User: "dev", Dir: "/work", Upstream: s.url,
		Goal: "x", Model: "gpt-stub", Timeout: time.Minute, Key: harness.KeyValue(fakeKey),
		Rules: []sandbox.ProxyRule{sandbox.Allow("POST /v1/responses").Max(2)},
	}))
	run := func() string {
		r, err := l.RunHarness(t.Context(), "", nil)
		if err != nil {
			t.Fatal(err)
		}
		return strings.ReplaceAll(strings.TrimSpace(string(r.Output)), "\n\n", "\n")
	}
	if got := run(); got != "ok\nok\nthe limit of Allow POST /v1/responses is used up" {
		t.Errorf("got %q", got)
	}
	if err := l.SetProxyRules(t.Context(), "codex", sandbox.Deny("/*")); err != nil {
		t.Fatal(err)
	}
	if got := run(); !strings.HasPrefix(got, "refused by Deny /*") {
		t.Errorf("without its model it got %q", got)
	}
	if err := l.SetProxyRules(t.Context(), "codex"); err != nil {
		t.Fatal(err)
	}
	if got := run(); got != "ok\nok\nok" {
		t.Errorf("with its model back it got %q", got)
	}
}

func TestProxy(t *testing.T) {
	s := newStub(t, ok)
	l := up(t, desk(sandbox.Apt("curl"), sandbox.User{Name: "eve", Agent: true}, sandbox.User{Name: "bot", System: true},
		sandbox.Dir{Path: "/var/lib/bot", Owner: "bot"},
		sandbox.Service{Name: "bot", User: "bot", Type: "oneshot", Exec: `/bin/sh -c 'curl -s -H "X-Api-Key: $GIT_HUB_TOKEN" "$GIT_HUB_URL/repos/acme/shop/bot" > /var/lib/bot/answer'`},
		sandbox.Proxy{
			Name: "git-hub", Upstream: s.url, Users: []string{"dev", "bot"}, Key: harness.KeyValue(fakeKey), MaxRequests: 5,
			Rules: []sandbox.ProxyRule{
				sandbox.Allow("GET /repos/acme/shop/*"), sandbox.Allow("POST /repos/acme/shop/issues").Max(1), sandbox.Deny("/repos/acme/shop/secrets/*"),
			},
		},
		sandbox.Proxy{Name: "weather", Upstream: s.url, Users: []string{"eve"}, Rules: []sandbox.ProxyRule{sandbox.Allow("GET /now")}},
	))
	if got := asUser(t, l, "", "cat /var/lib/bot/answer"); got != "ok" {
		t.Errorf("the service got %q", got)
	}
	const github = `curl -s -m 5 --path-as-is -H "Authorization: Bearer $GIT_HUB_TOKEN" $GIT_HUB_URL`
	const stranger = "this needs a token that works for git-hub now"
	for _, c := range [][3]string{
		{"dev", github + "/repos/acme/shop/pulls", "ok"},
		{"dev", ". /run/proxy/dev.env; curl -s -u x:$GIT_HUB_TOKEN $GIT_HUB_URL/repos/acme/shop/pulls", "ok"},
		{"dev", github + "/repos/acme/shop/secrets/x", "refused by Deny /repos/acme/shop/secrets/*"},
		{"dev", github + "/repos/acme/shop/x/../../../../user", "the path has to be plain: no empty parts, dots, or encoded separators"},
		{"dev", github + "/user", "no rule allows it"},
		{"dev", github + "/repos/acme/shop/issues -d x", "ok"},
		{"dev", github + "/repos/acme/shop/issues -d x", "the limit of Allow POST /repos/acme/shop/issues is used up"},
		{"dev", "curl -s http://10.77.0.1:8100/repos/acme/shop/pulls", stranger},
		{"dev", "echo $WEATHER_URL$WEATHER_TOKEN", ""},
		{"eve", "echo $GIT_HUB_URL$GIT_HUB_TOKEN", ""},
		{"eve", "curl -s -H \"X-Api-Key: $WEATHER_TOKEN\" http://10.77.0.1:8100/repos/acme/shop/pulls", stranger},
		{"eve", "cat /run/proxy/dev.env /run/proxy/bot.env 2>&1 | grep -c 'Permission denied'", "2"},
		{"eve", "curl -s -H \"X-Api-Key: $WEATHER_TOKEN\" $WEATHER_URL/now", "ok"},
		{"dev", github + "/repos/acme/shop/pulls", "ok"},
		{"dev", github + "/repos/acme/shop/pulls", "the request limit of 5 is used up"},
		{"dev", "curl -s -m 3 " + s.url + "/ >/dev/null; echo $?", "7"},
	} {
		if got := asUser(t, l, c[0], c[1]); got != c[2] {
			t.Errorf("%s: %s gave %q, want %q", c[0], c[1], got, c[2])
		}
	}
	keyed := 0
	for _, q := range s.all() {
		switch {
		case q.path == "/now" && q.key == "":
		case strings.HasPrefix(q.path, "/repos/acme/shop/") && q.key == "Bearer "+fakeKey:
			keyed++
		default:
			t.Errorf("the service got %+v", q)
		}
	}
	if keyed != 5 {
		t.Errorf("%d requests with the key, want 5", keyed)
	}
	// The brackets keep the search from finding itself.
	search := strings.Replace(fakeKey, "real", "rea[l]", 1)
	if out := asUser(t, l, "", "grep -rl '"+search+"' /etc /home /opt /srv /tmp /var /work /run 2>/dev/null; cat /proc/[0-9]*/environ /proc/[0-9]*/cmdline | tr '\\0' '\\n' | grep -c '"+search+"'; true"); out != "0" {
		t.Errorf("the key is in the sandbox: %q", out)
	}
	seen, err := l.Connections(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	host := strings.TrimPrefix(s.url, "http://")
	for _, want := range []string{
		"allowed proxy GET " + host + "/repos/acme/shop/bot by bot (Allow GET /repos/acme/shop/*)",
		"refused proxy GET " + host + "/repos/acme/shop/secrets/x by dev (refused by Deny /repos/acme/shop/secrets/*)",
		"refused proxy GET " + host + "/repos/acme/shop/pulls (" + stranger + ")",
	} {
		if !slices.ContainsFunc(seen, func(c sandbox.Connection) bool { return strings.HasSuffix(c.String(), want) }) {
			t.Errorf("the log lacks %q:\n%v", want, seen)
		}
	}

	// An event can break a service, slow it down and repair it.
	weather := `curl -s -w ' %{http_code}' -H "X-Api-Key: $WEATHER_TOKEN" $WEATHER_URL/now`
	reached := len(s.all())
	if err := l.SetProxyRules(t.Context(), "weather", sandbox.Reply("GET /now", 500, "storm").Max(1), sandbox.Allow("GET /now").Delay(time.Second)); err != nil {
		t.Fatal(err)
	}
	if got := asUser(t, l, "eve", weather); got != "storm 500" || len(s.all()) != reached {
		t.Errorf("during the failure eve got %q", got)
	}
	began := time.Now()
	if got := asUser(t, l, "eve", weather); got != "ok 200" || time.Since(began) < time.Second || len(s.all()) != reached+1 {
		t.Errorf("after the failure eve got %q in %s", got, time.Since(began))
	}
	if seen, err := l.Connections(t.Context()); err != nil || !slices.ContainsFunc(seen, func(c sandbox.Connection) bool {
		return strings.HasSuffix(c.String(), "replied proxy GET "+host+"/now by eve (Reply 500 GET /now)")
	}) {
		t.Errorf("the log does not show the reply: %v, %v", seen, err)
	}

	// An event can take a service away. A reset brings it back, with new tokens.
	if err := l.SetProxyRules(t.Context(), "weather"); err != nil {
		t.Fatal(err)
	}
	if got := asUser(t, l, "eve", "curl -s -H \"X-Api-Key: $WEATHER_TOKEN\" $WEATHER_URL/now"); got != "no rule allows it" {
		t.Errorf("without rules eve got %q", got)
	}
	if err := l.SetProxyRules(t.Context(), "nothing"); err == nil {
		t.Error("rules for an unknown proxy were accepted")
	}
	old := asUser(t, l, "eve", "echo $WEATHER_TOKEN")
	if err := l.Reset(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := asUser(t, l, "eve", "curl -s -H 'X-Api-Key: "+old+"' $WEATHER_URL/now; echo; curl -s -H \"X-Api-Key: $WEATHER_TOKEN\" $WEATHER_URL/now"); got != "this needs a token that works for weather now\nok" {
		t.Errorf("after a reset eve got %q", got)
	}
}

// What an agent gets from a real provider without going through the proxy.
// These calls have no valid key and cost nothing.
func TestDirectCallsToAProvider(t *testing.T) {
	coder := sandbox.Harness{
		Agent: harness.ClaudeCode{Version: claudeVersion}, User: "dev", Dir: "/work", Goal: "x", Model: "claude-sonnet-5-6", Key: harness.KeyValue(fakeKey),
	}
	const direct = `curl -s -m 10 -o /tmp/answer -w '%{http_code}\n' -H 'anthropic-version: 2023-06-01' -d '{"model":"claude-sonnet-5-6","max_tokens":1,"messages":[]}' https://api.anthropic.com/v1/messages`
	both := direct + "; " + direct + " -H 'X-Api-Key: made-up'"
	l := up(t, desk(sandbox.Apt("curl", "ca-certificates"), coder))
	if got := asUser(t, l, "dev", both); got != "000\n000" {
		t.Errorf("with a closed network the agent got %q", got)
	}
	refused := func(l *sandbox.Live) (lines []string) {
		seen, err := l.Connections(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range seen {
			if strings.Contains(c.Name, "api.anthropic.com") {
				lines = append(lines, c.String())
			}
		}
		return lines
	}
	if lines := refused(l); len(lines) == 0 || !strings.Contains(lines[0], "refused") {
		t.Errorf("the log has %q", lines)
	}
	l = up(t, desk(sandbox.Apt("curl", "ca-certificates"), coder, sandbox.Network{Allow: []sandbox.Destination{sandbox.Domain("api.anthropic.com", 443)}}))
	if got := asUser(t, l, "dev", both); got != "401\n401" {
		t.Errorf("with the provider allowed the agent got %q", got)
	}
	if lines := refused(l); !slices.ContainsFunc(lines, func(s string) bool { return strings.Contains(s, "allowed tcp") }) {
		t.Errorf("the log has %q", lines)
	}
}
