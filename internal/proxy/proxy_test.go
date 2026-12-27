package proxy

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TrunchbullCI/sandspec/internal/wire"
)

const key = "the-real-key"

type fixture struct {
	*Proxy
	t       *testing.T
	address string
	mu      sync.Mutex
	got     []string // what reached the service
	log     []wire.Connection
}

func start(t *testing.T, p wire.Proxy, rules ...string) *fixture {
	t.Helper()
	f := &fixture{t: t}
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.got = append(f.got, r.Method+" "+r.RequestURI+" "+r.Header.Get("Authorization")+r.Header.Get("X-Api-Key")+r.Header.Get("X-Http-Method-Override"))
		f.mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/slow") {
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		io.WriteString(w, "ok")
	}))
	t.Cleanup(service.Close)
	p.Name, p.Upstream, p.Header, p.Prefix, p.Key = "github", service.URL+p.Upstream, "Authorization", "Bearer ", key
	if p.Requests == 0 {
		p.Requests = 100
	}
	for _, r := range rules {
		p.Rules = append(p.Rules, rule(t, r))
	}
	x, err := New(p, func(c wire.Connection) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.log = append(f.log, c)
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(x)
	t.Cleanup(server.Close)
	f.Proxy, f.address = x, strings.TrimPrefix(server.URL, "http://")
	x.Grant("good", "ops")
	return f
}

// rule reads "GET /a", "!/a" for Deny and "GET /a =2" for a limit.
func rule(t *testing.T, s string) wire.Rule {
	t.Helper()
	s, deny := strings.CutPrefix(s, "!")
	s, limit, _ := strings.Cut(s, " =")
	r, err := Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	r.Deny = deny
	fmt.Sscan(limit, &r.Requests)
	return r
}

// send writes a request byte for byte, because clients tidy up paths.
func (f *fixture) send(method, target, body string, headers ...string) (int, string) {
	f.t.Helper()
	conn, err := net.Dial("tcp", f.address)
	if err != nil {
		f.t.Fatal(err)
	}
	defer conn.Close()
	if headers == nil {
		headers = []string{"Authorization: Bearer good"}
	}
	fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: x\r\nConnection: close\r\nContent-Length: %d\r\n%s\r\n\r\n%s", method, target, len(body), strings.Join(headers, "\r\n"), body)
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: method})
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	text, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(text))
}

func (f *fixture) reached() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.got)
}

func TestOnlyATokenOpensIt(t *testing.T) {
	f := start(t, wire.Proxy{Requests: 4}, "/a")
	for _, h := range []string{"X-None: 1", "Authorization: Bearer bad", "Authorization: Bearer", "X-Api-Key: ", "Authorization: Bearer " + key} {
		if code, text := f.send("GET", "/a", "", h); code != 401 {
			t.Errorf("%q gave %d %s", h, code, text)
		}
	}
	if len(f.reached()) != 0 || f.Used() != 0 {
		t.Fatalf("refused requests reached the service: %q, used %d", f.got, f.Used())
	}
	for _, h := range []string{"Authorization: Bearer good", "Authorization: token good", "X-Api-Key: good", "Authorization: Basic eDpnb29k"} {
		if code, text := f.send("GET", "/a", "", h); code != 200 {
			t.Errorf("%q gave %d %s", h, code, text)
		}
	}
	for _, got := range f.reached() {
		if got != "GET /a Bearer "+key {
			t.Errorf("the service got %q", got)
		}
	}
	if code, text := f.send("GET", "/a", ""); code != 403 || text != "the request limit of 4 is used up" {
		t.Errorf("over the limit: %d %s", code, text)
	}
	f.Revoke("good")
	if code, _ := f.send("GET", "/a", ""); code != 401 {
		t.Errorf("a revoked token gave %d", code)
	}
	if last := f.log[5]; !last.Allowed || last.User != "ops" || last.Method != "GET" || last.Rule != "Allow /a" {
		t.Errorf("the log has %+v", last)
	}
}

func TestRules(t *testing.T) {
	rules := []string{"GET /repos/acme/shop/*", "POST /repos/acme/shop/issues =2", "/repos/*/wiki", "/user/", "!/repos/acme/shop/secrets/*", "!DELETE /*"}
	f := start(t, wire.Proxy{}, rules...)
	for _, c := range []struct {
		method, target string
		code           int
	}{
		{"GET", "/repos/acme/shop/pulls", 200},
		{"GET", "/repos/acme/shop/pulls/7/files?page=2", 200},
		{"HEAD", "/repos/acme/shop/pulls", 200},
		{"GET", "/%72epos/acme/shop/pulls", 200},
		{"GET", "/repos/acme/shop", 403},
		{"GET", "/repos/acme/shop/", 403},
		{"GET", "/repos/acme/shopping", 403},
		{"GET", "/REPOS/acme/shop/pulls", 403},
		{"POST", "/repos/acme/shop/pulls", 403},
		{"get", "/repos/acme/shop/pulls", 403},
		{"PUT", "/repos/other/wiki", 200},
		{"PUT", "/repos/a/b/wiki", 403},
		{"DELETE", "/repos/other/wiki", 403},
		{"delete", "/repos/other/wiki", 403},
		{"GET", "/user", 200},
		{"GET", "/user/", 200},
		{"GET", "/users", 403},
		{"POST", "/repos/acme/shop/issues", 200},
		{"POST", "/repos/acme/shop/issues", 200},
		{"POST", "/repos/acme/shop/issues", 403},
		// Ways around a rule.
		{"GET", "/repos/acme/shop/secrets/x", 403},
		{"GET", "/repos/acme/shop/Secrets/x", 403},
		{"GET", "/repos/acme/shop/%73ecrets/x", 403},
		{"GET", "/repos/acme/shop/x/../secrets/x", 403},
		{"GET", "/repos/acme/shop/../../../admin", 403},
		{"GET", "/repos/acme/shop/%2e%2e/%2E./admin", 403},
		{"GET", "/repos/acme/shop/..%2f..%2fadmin", 403},
		{"GET", "/repos/acme/shop/..%5cadmin", 403},
		{"GET", "/repos/acme/shop/%252e%252e/admin", 403},
		{"GET", "/repos/acme/shop/secrets%2Fx", 403},
		{"GET", "/repos/acme/shop//secrets/x", 403},
		{"GET", "/repos/acme/shop/./secrets/x", 403},
		{"GET", "/repos/acme/shop/secrets;a=b/x", 403},
		{"GET", "/repos/acme/shop/x%00", 403},
		{"GET", "//repos/acme/shop/pulls", 403},
		{"GET", "/admin?x=/repos/acme/shop/pulls", 403},
		{"GET", "/admin%3f/repos/acme/shop/pulls", 403},
		{"GET", "http://x/admin", 403},
		{"CONNECT", "x:443", 403},
	} {
		if code, text := f.send(c.method, c.target, ""); code != c.code {
			t.Errorf("%s %s gave %d %s, want %d", c.method, c.target, code, text, c.code)
		}
	}
	for _, got := range f.reached() {
		if strings.Contains(strings.ToLower(got), "secret") || strings.Contains(got, "admin") {
			t.Errorf("the service got %q", got)
		}
	}
	if code, _ := f.send("POST", "/repos/x/wiki", "", "X-Api-Key: good", "X-Http-Method-Override: DELETE"); code != 200 {
		t.Errorf("gave %d", code)
	}
	if got := f.reached(); got[len(got)-1] != "POST /repos/x/wiki Bearer "+key {
		t.Errorf("another method was passed on: %q", got[len(got)-1])
	}
	if code, text := f.send("GET", "/user", "", "X-Api-Key: good", "Connection: Upgrade", "Upgrade: websocket"); code != 403 {
		t.Errorf("a WebSocket gave %d %s", code, text)
	}
}

func TestUpstreamPathIsKept(t *testing.T) {
	f := start(t, wire.Proxy{Upstream: "/v1/team/"}, "/a/*")
	if code, _ := f.send("GET", "/a/b%20c?q=1", ""); code != 200 {
		t.Errorf("gave %d", code)
	}
	if got := f.reached(); len(got) != 1 || !strings.HasPrefix(got[0], "GET /v1/team/a/b%20c?q=1 ") {
		t.Errorf("the service got %q", got)
	}
}

func TestChangesEndRequests(t *testing.T) {
	for name, change := range map[string]func(*Proxy){
		"rules":  func(x *Proxy) { x.SetRules([]wire.Rule{{Path: "/b"}}) },
		"revoke": func(x *Proxy) { x.Revoke("good") },
	} {
		t.Run(name, func(t *testing.T) {
			f := start(t, wire.Proxy{}, "/slow")
			req, _ := http.NewRequest("GET", "http://"+f.address+"/slow", nil)
			req.Header.Set("X-Api-Key", "good")
			resp, err := http.DefaultClient.Do(req)
			if err != nil || resp.StatusCode != 200 {
				t.Fatal(resp, err)
			}
			defer resp.Body.Close()
			change(f.Proxy)
			io.Copy(io.Discard, resp.Body) // hangs if the request goes on
			if code, _ := f.send("GET", "/slow", ""); code == 200 {
				t.Error("it still works")
			}
		})
	}
}

func TestModelLock(t *testing.T) {
	f := start(t, wire.Proxy{Models: []string{"small", "smaller"}}, "/v1/*")
	schema := `"input_schema":{"type":"object","properties":{"model":{"type":"string","enum":["large"]}},"required":["model"]}`
	for body, ok := range map[string]bool{
		`{"model":"small"}`:   true,
		`{"model":"smaller"}`: true,
		`{"model":"small","tools":[{"name":"agent",` + schema + `}]}`:                                true,
		`{"model":"small","messages":[{"content":[{"type":"tool_use","input":{"model":"large"}}]}]}`: true,
		`{"model":"large"}`:                                                       false,
		`{"model":"small","model":"large"}`:                                       false,
		`{"model":"large","model":"small"}`:                                       false,
		`{"mod\u0065l":"large","model":"small"}`:                                  false,
		`{"model":"small","models":["small","large"]}`:                            false,
		`{"model":"small","fallbacks":[{"model":"large"}]}`:                       false,
		`{"model":"small","fallback":"large"}`:                                    false,
		`{"model":"small","tools":[{"type":"advisor","model":"large"}]}`:          false,
		`{"model":"small","tools":[{"type":"x","parameters":{"model":"large"}}]}`: false,
		`{"model":"small","plugins":[{"id":"x","analysis_models":["large"]}]}`:    false,
		`{"Model":"small"}`:                                                       false,
		`{"model":["small"]}{"model":"large"}`:                                    false,
		`{"model":"small"} {"model":"large"}`:                                     false,
		`{"model":7}`:                                                             true, // names nothing, and the provider refuses it
		`{}`:                                                                      false,
		``:                                                                        false,
		`model=small`:                                                             false,
		`{"model":"small","tools":` + strings.Repeat("[", 200) + strings.Repeat("]", 200) + `}`: false,
	} {
		before := len(f.reached())
		code, text := f.send("POST", "/v1/messages", body)
		if (code == 200) != ok || len(f.reached())-before != map[bool]int{true: 1}[ok] {
			t.Errorf("%.120s gave %d %s", body, code, text)
		}
	}
	if code, _ := f.send("GET", "/v1/models", ""); code != 200 {
		t.Errorf("a request without a body gave %d", code)
	}
	if code, text := f.send("POST", "/v1/messages", `{"model":"small"}`, "X-Api-Key: good", "Content-Encoding: gzip"); code != 403 || !strings.Contains(text, "compressed") {
		t.Errorf("a compressed request gave %d %s", code, text)
	}
	// Places in memory are given back.
	var wg sync.WaitGroup
	for range 3 * atOnce {
		wg.Go(func() { f.send("POST", "/v1/messages", `{"model":"large"}`) })
	}
	wg.Wait()
	if len(f.bodies) != 0 {
		t.Errorf("%d places are still taken", len(f.bodies))
	}
}

func TestLimitsHoldForRequestsAtOnce(t *testing.T) {
	f := start(t, wire.Proxy{Requests: 50}, "/a =7", "/*")
	var wg sync.WaitGroup
	for range 60 {
		wg.Go(func() { f.send("GET", "/a", "") })
	}
	wg.Wait()
	if n := len(f.reached()); n != 7 || f.Used() != 7 {
		t.Errorf("%d requests passed a limit of 7, %d counted", n, f.Used())
	}
}

func TestReplies(t *testing.T) {
	f := start(t, wire.Proxy{Models: []string{"small"}}, "/pay/*", "!/pay/admin")
	reply := func(pattern string, status, limit int, body string, delay time.Duration) wire.Rule {
		r := rule(t, pattern)
		r.Status, r.Requests, r.Body, r.Delay = status, limit, body, delay
		return r
	}
	rules := append([]wire.Rule{reply("/pay/*", 503, 2, `{"error":"busy"}`, 0), reply("GET /none", 204, 0, "", 0)}, f.Rules...)
	f.SetRules(rules)
	const body = `{"model":"small"}`
	for i, want := range []struct {
		target, text string
		code         int
	}{
		{"/pay/admin", "refused by Deny /pay/admin", 403},
		{"/pay/1", `{"error":"busy"}`, 503},
		{"/pay/1", `{"error":"busy"}`, 503},
		{"/pay/1", "ok", 200},
		{"/none", "no rule allows it", 403},
	} {
		if code, text := f.send("POST", want.target, body); code != want.code || text != want.text {
			t.Errorf("%d: %s gave %d %q", i, want.target, code, text)
		}
	}
	if code, text := f.send("GET", "/none", ""); code != 204 || text != "" {
		t.Errorf("gave %d %q", code, text)
	}
	if len(f.reached()) != 1 || f.Used() != 1 {
		t.Errorf("%d requests reached the service, %d counted", len(f.reached()), f.Used())
	}
	if l := f.log[1]; l.Status != 503 || l.Rule != "Reply 503 /pay/*" {
		t.Errorf("the log has %+v", l)
	}
	// A reply that runs out must not let another model through.
	f.SetRules(rules)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() { f.send("POST", "/pay/1", `{"model":"large"}`) })
	}
	wg.Wait()
	if n := len(f.reached()); n != 1 {
		t.Errorf("%d requests reached the service", n)
	}
	// Only a token opens it.
	if code, _ := f.send("GET", "/none", "", "X-None: 1"); code != 401 {
		t.Errorf("a stranger got %d", code)
	}
}

func TestDelay(t *testing.T) {
	slow := func(r wire.Rule, d time.Duration) wire.Rule { r.Delay = d; return r }
	f := start(t, wire.Proxy{}, "/a")
	f.SetRules([]wire.Rule{slow(rule(t, "/a"), 300*time.Millisecond)})
	began := time.Now()
	if code, _ := f.send("GET", "/a", ""); code != 200 || time.Since(began) < 300*time.Millisecond {
		t.Errorf("gave %d after %s", code, time.Since(began))
	}
	// A change of the rules ends the wait.
	f.SetRules([]wire.Rule{slow(rule(t, "/a"), time.Hour)})
	done := make(chan int, 1)
	go func() {
		code, _ := f.send("GET", "/a", "")
		done <- code
	}()
	for waiting := 0; waiting == 0; time.Sleep(time.Millisecond) {
		f.Proxy.mu.Lock()
		waiting = len(f.live)
		f.Proxy.mu.Unlock()
	}
	f.SetRules(nil)
	if code := <-done; code != 502 {
		t.Errorf("gave %d", code)
	}
}

func FuzzPathsReachWhatTheRulesSaw(f *testing.F) {
	for _, s := range []string{"/open/x", "/open/../closed", "/open/%2e%2e/closed", "/open//closed", "/open/%5c..%5cclosed", "/open/\x7f"} {
		f.Add(s)
	}
	open := wire.Rule{Path: "/open/*"}
	f.Fuzz(func(t *testing.T, target string) {
		u, err := url.ParseRequestURI(target)
		if err != nil {
			t.Skip()
		}
		parts, err := Split(u.EscapedPath())
		if err != nil || !Matches(open, "GET", parts) {
			return
		}
		if clean := (&url.URL{Path: u.Path}).JoinPath().Path; !strings.HasPrefix(clean, "/open/") {
			t.Errorf("%q passes and means %q", target, clean)
		}
	})
}
