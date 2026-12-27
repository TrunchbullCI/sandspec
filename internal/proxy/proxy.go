// Package proxy stands for an outside service in a sandbox. It runs outside,
// checks who calls and what for, and adds a key that never goes inside.
package proxy

import (
	"bytes"
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/TrunchbullCI/sandspec/internal/wire"
)

const (
	// maxBody is the largest request that is read to find its model.
	maxBody = 32 << 20
	// atOnce is how many such requests are held in memory.
	atOnce = 8
)

// Proxy is one declared service.
type Proxy struct {
	wire.Proxy
	log     func(wire.Connection)
	host    string
	forward *httputil.ReverseProxy
	bodies  chan struct{}

	mu     sync.Mutex
	tokens map[string]string // the user of each
	rules  []wire.Rule
	counts []int // forwarded for each rule
	used   int
	live   map[*call]bool
}

// call is one request on its way.
type call struct {
	token, method string
	parts         []string
	cancel        context.CancelFunc
	answered      bool // by a rule, and not forwarded
}

// decision is what the rules say about a request.
type decision struct {
	rules  []int // that apply, all Allow or a single Reply
	reason string
}

// New returns a proxy that refuses everyone until Grant.
func New(p wire.Proxy, log func(wire.Connection)) (*Proxy, error) {
	upstream, err := url.Parse(p.Upstream)
	if err != nil {
		return nil, err
	}
	x := &Proxy{
		Proxy: p, log: log, host: cmp.Or(upstream.Host+strings.TrimSuffix(upstream.Path, "/"), p.Name),
		bodies: make(chan struct{}, atOnce), tokens: map[string]string{}, live: map[*call]bool{},
	}
	x.SetRules(p.Rules)
	x.forward = &httputil.ReverseProxy{
		FlushInterval: -1,
		Rewrite: func(r *httputil.ProxyRequest) {
			// Send the path in the form the rules saw.
			r.Out.URL.Path, r.Out.URL.RawPath = r.In.URL.Path, ""
			r.SetURL(upstream)
			for _, h := range append([]string{"Cookie", p.Header}, slices.Concat(tokenHeaders, otherRequest)...) {
				r.Out.Header.Del(h)
			}
			if p.Key != "" {
				r.Out.Header.Set(p.Header, p.Prefix+p.Key)
			}
		},
		ModifyResponse: func(r *http.Response) error {
			r.Header.Del("Set-Cookie")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			http.Error(w, p.Name+" cannot be reached: "+err.Error(), http.StatusBadGateway)
		},
	}
	return x, nil
}

var (
	tokenHeaders = []string{"Authorization", "X-Api-Key"}
	// otherRequest are headers that make some servers read another method or
	// path than the one that was checked.
	otherRequest = []string{"X-Http-Method-Override", "X-Http-Method", "X-Method-Override", "X-Original-Url", "X-Rewrite-Url"}
)

// Grant lets whoever holds the token in, as a user.
func (x *Proxy) Grant(token, user string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.tokens[token] = user
}

// Revoke ends a token and the requests made with it.
func (x *Proxy) Revoke(token string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	delete(x.tokens, token)
	for c := range x.live {
		if c.token == token {
			c.cancel()
		}
	}
}

// SetRules replaces the rules, starts their limits again and ends requests
// that they no longer allow.
func (x *Proxy) SetRules(rules []wire.Rule) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.rules, x.counts = rules, make([]int, len(rules))
	for c := range x.live {
		if d := x.match(c.method, c.parts); d.rules == nil || (x.rules[d.rules[0]].Status != 0) != c.answered {
			c.cancel()
		}
	}
}

// Used is how many requests were forwarded.
func (x *Proxy) Used() int {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.used
}

// caller finds out who sent a request. The token can be where the service
// expects a key, or in one of the usual places.
func (x *Proxy) caller(r *http.Request) (token, user string, ok bool) {
	_, password, _ := r.BasicAuth()
	given := []string{password}
	for _, h := range append([]string{x.Header}, tokenHeaders...) {
		v := r.Header.Get(h)
		given = append(given, v[strings.LastIndexByte(v, ' ')+1:])
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	for t, u := range x.tokens {
		for _, g := range given {
			if subtle.ConstantTimeCompare([]byte(g), []byte(t)) == 1 {
				return t, u, true
			}
		}
	}
	return "", "", false
}

// match applies the rules: Deny first, then Reply, then Allow. A Reply that is
// used up no longer counts. The lock is held.
func (x *Proxy) match(method string, parts []string) decision {
	var allowed []int
	reply := -1
	for i, r := range x.rules {
		switch {
		case !Matches(r, method, parts):
		case r.Deny:
			return decision{reason: "refused by " + r.String()}
		case r.Status == 0:
			allowed = append(allowed, i)
		case reply < 0 && (r.Requests == 0 || x.counts[i] < r.Requests):
			reply = i
		}
	}
	if reply >= 0 {
		return decision{rules: []int{reply}}
	}
	if allowed == nil {
		return decision{reason: "no rule allows it"}
	}
	return decision{rules: allowed}
}

// admit decides on a request and takes it off the limits, unless it would be
// forwarded and its model is not checked yet. The rule is the one that
// decided, with the longest delay of all that apply.
func (x *Proxy) admit(c *call, checked bool) (rule wire.Rule, admitted bool, reason string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if _, ok := x.tokens[c.token]; !ok {
		return rule, false, "its token has ended"
	}
	d := x.match(c.method, c.parts)
	if d.rules == nil {
		return rule, false, d.reason
	}
	rule = x.rules[d.rules[0]]
	c.answered = rule.Status != 0
	for _, i := range d.rules {
		r := x.rules[i]
		if r.Requests > 0 && x.counts[i] >= r.Requests {
			return rule, false, fmt.Sprintf("the limit of %s is used up", r)
		}
		rule.Delay = max(rule.Delay, r.Delay)
	}
	if !c.answered && x.used >= x.Requests {
		return rule, false, fmt.Sprintf("the request limit of %d is used up", x.Requests)
	}
	if !c.answered && !checked {
		return rule, false, ""
	}
	for _, i := range d.rules {
		x.counts[i]++
	}
	if !c.answered {
		x.used++
	}
	x.live[c] = true
	return rule, true, ""
}

func (x *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	line := wire.Connection{Time: time.Now(), Protocol: "proxy", Method: r.Method, Name: x.host + r.URL.EscapedPath()}
	if len(x.Models) > 0 {
		line.Protocol = "model"
	}
	refuse := func(status int, reason string) {
		line.Reason = reason
		x.log(line)
		http.Error(w, reason, status)
	}
	token, user, ok := x.caller(r)
	if !ok {
		refuse(http.StatusUnauthorized, "this needs a token that works for "+x.Name+" now")
		return
	}
	line.User = user
	parts, err := Split(r.URL.EscapedPath())
	if err != nil {
		refuse(http.StatusForbidden, err.Error())
		return
	}
	if r.Header.Get("Upgrade") != "" {
		refuse(http.StatusForbidden, "only plain requests are forwarded, not WebSockets")
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	r = r.WithContext(ctx)
	c := &call{token: token, method: r.Method, parts: parts, cancel: cancel}
	checked := len(x.Models) == 0 || r.ContentLength == 0 && (r.Method == "GET" || r.Method == "HEAD")
	rule, admitted, reason := x.admit(c, checked)
	if reason == "" && !admitted {
		release, err := x.checkModel(r)
		defer release()
		if err != nil {
			refuse(http.StatusForbidden, err.Error())
			return
		}
		rule, _, reason = x.admit(c, true)
	}
	if reason != "" {
		refuse(http.StatusForbidden, reason)
		return
	}
	defer x.finish(c)
	line.Allowed, line.Rule, line.Status = true, rule.String(), rule.Status
	x.log(line)
	select {
	case <-time.After(rule.Delay):
	case <-ctx.Done():
		http.Error(w, "the rules changed", http.StatusBadGateway)
		return
	}
	if c.answered {
		answer(w, rule)
		return
	}
	x.forward.ServeHTTP(w, r)
}

func (x *Proxy) finish(c *call) {
	x.mu.Lock()
	defer x.mu.Unlock()
	delete(x.live, c)
}

func answer(w http.ResponseWriter, r wire.Rule) {
	kind := "text/plain; charset=utf-8"
	if json.Valid([]byte(r.Body)) {
		kind = "application/json"
	}
	w.Header().Set("Content-Type", kind)
	w.WriteHeader(r.Status)
	_, _ = io.WriteString(w, r.Body) // refused for a status without a body
}

// checkModel reads the request and puts it back. It has to be called before
// anything is sent.
func (x *Proxy) checkModel(r *http.Request) (release func(), err error) {
	select {
	case x.bodies <- struct{}{}:
	case <-r.Context().Done():
		return func() {}, r.Context().Err()
	}
	release = sync.OnceFunc(func() { <-x.bodies })
	if r.Header.Get("Content-Encoding") != "" {
		return release, errors.New("a compressed request cannot be checked for its model")
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		return release, err
	}
	if len(data) > maxBody {
		return release, fmt.Errorf("the request is larger than %d MiB", maxBody>>20)
	}
	asked, err := models(data)
	if err != nil {
		return release, err
	}
	for _, m := range asked {
		if !slices.Contains(x.Models, m) {
			return release, fmt.Errorf("the model %q is not declared", m)
		}
	}
	r.Body, r.ContentLength, r.TransferEncoding = &sent{bytes.NewReader(data), release}, int64(len(data)), nil
	return release, nil
}

// sent gives up its place once the request has gone out.
type sent struct {
	io.Reader
	release func()
}

func (s *sent) Close() error {
	s.release()
	return nil
}
