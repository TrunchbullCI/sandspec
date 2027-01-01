package sandbox

import (
	"archive/tar"
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/TrunchbullCI/sandspec/backend"
	"github.com/TrunchbullCI/sandspec/harness"
	"github.com/TrunchbullCI/sandspec/internal/wire"
)

// Options are choices of one run rather than of the declaration.
type Options struct {
	// TTL is how long the sandbox may live, whether or not anyone is
	// connected. The default is one hour.
	TTL time.Duration
	// Progress receives a line for every step of the build.
	Progress func(string)
}

// Live is a running sandbox. Its methods act as root, for the person who
// declared it, unless a [Cmd] names an agent.
type Live struct {
	client  *client
	sandbox *Sandbox
	ready   wire.Ready
	keys    []string

	mu     sync.Mutex
	tokens []string // of harnesses
}

// Secrets returns every value that must not be in a result: those marked with
// [Secret], API keys, and the tokens that stand for them in the sandbox.
func (l *Live) Secrets() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Concat(l.sandbox.spec.secrets, l.keys, l.ready.Tokens, l.tokens)
}

// Truncated reports whether the logs were full, so that their end is missing.
func (l *Live) Truncated(ctx context.Context) (transcript, connections bool, err error) {
	info, err := l.client.info(ctx)
	return info.RunsCut, info.ConnectionsCut, err
}

// Report says what was started.
type Report struct {
	Base    string // image with its digest
	Arch    string
	Built   int // layers that were not cached
	Build   time.Duration
	Boot    time.Duration
	Verify  time.Duration
	Limits  []backend.Protection // confirmed by reading them back
	Notices []string
}

// Up builds the sandbox on a host, starts it, and checks that it matches the
// declaration. It replaces a sandbox that already runs there.
func (s *Sandbox) Up(ctx context.Context, host Host, o Options) (*Live, error) {
	if err := s.Check(); err != nil {
		return nil, fmt.Errorf("the declaration has mistakes:\n%w", err)
	}
	c := newClient(host)
	info, err := c.info(ctx)
	if err != nil {
		c.close()
		return nil, err
	}
	l, err := s.up(ctx, c, info.Arch, o)
	if err != nil {
		c.close()
		return nil, err
	}
	return l, nil
}

// CheckKeys reports keys of harnesses and proxies that cannot be read. Up does
// so as well, but only once there is a host.
func (s *Sandbox) CheckKeys() error {
	_, err := s.spec.keys()
	return err
}

// keys reads the key of every proxy, in the order of the plan.
func (s *spec) keys() ([]string, error) {
	var keys []string
	for _, h := range s.harnesses {
		k, err := h.Key.Read()
		if err != nil {
			return nil, fmt.Errorf("Harness %s: %w", h.Agent.Name(), err)
		}
		keys = append(keys, k)
	}
	for _, p := range s.proxies {
		k := ""
		if !p.Key.IsZero() {
			var err error
			if k, err = p.Key.Read(); err != nil {
				return nil, fmt.Errorf("Proxy %s: %w", p.Name, err)
			}
		}
		keys = append(keys, k)
	}
	return keys, nil
}

func (s *Sandbox) up(ctx context.Context, c *client, arch string, o Options) (*Live, error) {
	locks, err := readLock(s.spec.lockFile)
	if err != nil {
		return nil, err
	}
	plan, err := s.spec.compile(arch, locks[arch])
	if err != nil {
		return nil, err
	}
	keys, err := s.spec.keys()
	if err != nil {
		return nil, err
	}
	for i := range plan.Proxies {
		plan.Proxies[i].Key = keys[i]
	}
	ready, err := c.progress(ctx, "/up", wire.UpRequest{Plan: *plan, TTL: o.TTL}, o.Progress)
	if err != nil {
		return nil, err
	}
	return &Live{client: c, sandbox: s, ready: *ready, keys: keys}, s.spec.writeLock(arch, ready.Base, ready.Records)
}

// Attach connects to a sandbox that is already running.
func (s *Sandbox) Attach(ctx context.Context, host Host) (*Live, error) {
	c := newClient(host)
	info, err := c.info(ctx)
	if err == nil && info.Sandbox == "" {
		err = errors.New("no sandbox is running there")
	}
	if err == nil && info.Sandbox != s.spec.name {
		err = fmt.Errorf("another sandbox is running there: %s", info.Sandbox)
	}
	if err != nil {
		c.close()
		return nil, err
	}
	keys, _ := s.spec.keys() // not needed any more, but known if they are set
	return &Live{client: c, sandbox: s, keys: keys}, nil
}

// Report describes the sandbox after Up or Reset.
func (l *Live) Report() Report {
	r := Report{
		Base: l.ready.Base, Arch: l.ready.Arch, Built: l.ready.Built,
		Build: l.ready.Build, Boot: l.ready.Boot, Verify: l.ready.Verify, Notices: l.ready.Warnings,
	}
	_ = json.Unmarshal(l.ready.Enforced, &r.Limits)
	return r
}

// Reset goes back to the start: a clean copy, booted and checked again.
func (l *Live) Reset(ctx context.Context) error {
	ready, err := l.client.progress(ctx, "/reset", nil, nil)
	if err != nil {
		return err
	}
	l.ready = *ready
	return nil
}

// Down stops the sandbox and the helper. The VM itself belongs to its host.
func (l *Live) Down(ctx context.Context) error {
	err := l.client.post(ctx, "/quit", nil)
	return errors.Join(err, l.Close())
}

// Close ends the connection. The sandbox keeps running until its TTL.
func (l *Live) Close() error { return l.client.close() }

// Cmd is a command to run in the sandbox.
type Cmd struct {
	// User is an agent's name. Empty means root, for you and never for an
	// agent.
	User string
	Args []string
	// Shell is a script for /bin/sh, instead of Args.
	Shell   string
	Dir     string // the user's home by default
	Env     map[string]string
	Stdin   io.Reader
	Stdout  io.Writer
	Stderr  io.Writer
	Timeout time.Duration
}

// Result is how a command ended.
type Result struct {
	Stdout []byte // only if Cmd.Stdout is nil
	Stderr []byte // only if Cmd.Stderr is nil
	Exit   backend.Exit
	// Enforced lists what was confirmed about an agent's process before it
	// ran.
	Enforced []backend.Protection
}

// Run runs a command until it ends, along with everything it started. A
// command that fails is a Result and not an error.
func (l *Live) Run(ctx context.Context, c Cmd) (Result, error) {
	kind := ""
	if c.User != "" && c.User != "root" {
		kind = "agent"
	}
	return l.run(ctx, c, wire.Exec{Kind: kind})
}

const maxResult = 8 << 20

func (l *Live) run(ctx context.Context, c Cmd, x wire.Exec) (Result, error) {
	x.Args, x.User, x.Dir, x.Env, x.Timeout = c.Args, c.User, c.Dir, c.Env, c.Timeout
	if c.Shell != "" {
		x.Args = []string{"/bin/sh", "-c", c.Shell}
	}
	head, err := json.Marshal(x)
	if err != nil {
		return Result{}, err
	}
	stdin := c.Stdin
	if stdin == nil {
		stdin = strings.NewReader("")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	body := io.MultiReader(bytes.NewReader(append(head, '\n')), stdin)
	resp, err := l.client.do(ctx, "POST", "/exec", body)
	if err != nil {
		return Result{}, err
	}
	defer resp.Body.Close()
	var out, diagnostics bytes.Buffer
	stdout, stderr := c.Stdout, c.Stderr
	if stdout == nil {
		stdout = &limited{&out}
	}
	if stderr == nil {
		stderr = &limited{&diagnostics}
	}
	var r Result
	dec := json.NewDecoder(resp.Body)
	for {
		var chunk wire.Chunk
		if err := dec.Decode(&chunk); err != nil {
			if ctx.Err() != nil {
				err = ctx.Err()
			}
			return r, fmt.Errorf("the connection to the sandbox ended: %w", err)
		}
		switch {
		case chunk.Error != "":
			return r, errors.New(chunk.Error)
		case chunk.Enforced != nil:
			_ = json.Unmarshal(chunk.Enforced, &r.Enforced)
		case chunk.Exit != nil:
			r.Stdout, r.Stderr = out.Bytes(), diagnostics.Bytes()
			return r, json.Unmarshal(chunk.Exit, &r.Exit)
		default:
			if _, err := stdout.Write(chunk.Out); err != nil {
				return r, err
			}
			if _, err := stderr.Write(chunk.Err); err != nil {
				return r, err
			}
		}
	}
}

// limited keeps the start of a command's output.
type limited struct{ b *bytes.Buffer }

func (l *limited) Write(p []byte) (int, error) {
	l.b.Write(p[:min(len(p), max(0, maxResult-l.b.Len()))])
	return len(p), nil
}

// Ping reports whether the host still answers.
func (l *Live) Ping(ctx context.Context) error {
	_, err := l.client.info(ctx)
	return err
}

// Shell runs a script as root and returns its output. A script that fails is
// an error.
func (l *Live) Shell(ctx context.Context, script string) (string, error) {
	r, err := l.Run(ctx, Cmd{Shell: script})
	if err == nil && (r.Exit.Code != 0 || r.Exit.Signal != "") {
		err = fmt.Errorf("%q %s: %s", script, r.Exit, bytes.TrimSpace(r.Stderr))
	}
	return string(r.Stdout), err
}

// ReadFile reads a file as root. It does not follow a link, because an agent
// may have made it.
func (l *Live) ReadFile(ctx context.Context, name string) ([]byte, error) {
	r, err := l.Run(ctx, Cmd{Args: []string{"dd", "if=" + name, "iflag=nofollow", "bs=64k", "status=none"}})
	if err == nil && r.Exit.Code != 0 {
		err = fmt.Errorf("read %s: %s", name, bytes.TrimSpace(r.Stderr))
	}
	return r.Stdout, err
}

// Fetch copies a file or directory out of the sandbox into dir. Links are
// skipped.
func (l *Live) Fetch(ctx context.Context, name, dir string) error {
	if !path.IsAbs(name) {
		return fmt.Errorf("fetch %q: the path must be absolute", name)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	r, w := io.Pipe()
	unpacked := make(chan error, 1)
	go func() {
		err := unpackInto(root, r)
		r.CloseWithError(err)
		unpacked <- err
	}()
	name = path.Clean(name)
	result, err := l.Run(ctx, Cmd{
		Args: []string{"tar", "-C", path.Dir(name), "-cf", "-", "--", path.Base(name)}, Stdout: w,
	})
	w.Close()
	if err := errors.Join(err, <-unpacked); err != nil {
		return fmt.Errorf("fetch %s: %w", name, err)
	}
	if result.Exit.Code != 0 {
		return fmt.Errorf("fetch %s: %s", name, bytes.TrimSpace(result.Stderr))
	}
	return nil
}

func unpackInto(root *os.Root, r io.Reader) error {
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			_, err = io.Copy(io.Discard, r)
			return err
		}
		if err != nil {
			return err
		}
		name := filepath.FromSlash(strings.TrimPrefix(path.Clean("/"+h.Name), "/"))
		switch h.Typeflag {
		case tar.TypeDir:
			err = root.MkdirAll(name, 0o755)
		case tar.TypeReg:
			var f *os.File
			if err = root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
				return err
			}
			if f, err = root.OpenFile(name, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644); err != nil {
				return err
			}
			_, err = io.Copy(f, tr)
			err = errors.Join(err, f.Close())
		}
		if err != nil {
			return err
		}
	}
}

// Dial connects to a port in Network.Open, from outside the sandbox.
func (l *Live) Dial(ctx context.Context, port int) (net.Conn, error) {
	ctx, cancel := context.WithCancel(ctx)
	r, w := io.Pipe()
	resp, err := l.client.do(ctx, "POST", "/dial?port="+strconv.Itoa(port), r)
	if err != nil {
		cancel()
		return nil, err
	}
	return &pipeConn{Reader: resp.Body, Writer: w, close: func() error {
		cancel()
		w.Close()
		return resp.Body.Close()
	}}, nil
}

// Page is the answer to [Live.Get].
type Page struct {
	Status int
	Header http.Header
	Body   []byte
	// Took is how long the server needed, with the connection to it. It is
	// measured on the VM, so the way from there to this program is not in it.
	Took time.Duration
}

// ErrNoAnswer is in the error of a request that the server in the sandbox did
// not answer. Another error means that nobody knows, for example because the
// connection to the VM ended.
var ErrNoAnswer = errors.New("the server did not answer")

type noAnswer struct{ reason string }

func (e noAnswer) Error() string { return e.reason }
func (noAnswer) Is(e error) bool { return e == ErrNoAnswer }

// Get requests a page from a web server in the sandbox, from outside.
func (l *Live) Get(ctx context.Context, port int, target string) (Page, error) {
	answers, err := l.ask(ctx, wire.Ask{Port: port, Paths: []string{target}, Body: maxResult})
	if err != nil {
		return Page{}, err
	}
	for a := range answers {
		return a.Page, a.Err
	}
	return Page{}, cmp.Or(ctx.Err(), errors.New("the connection to the sandbox ended"))
}

// Watch is a series of requests for [Live.Watch].
type Watch struct {
	Port  int
	Paths []string
	// Every is the time until the first request, and from each to the next.
	Every time.Duration
	// Limit is how long the server may take for each answer.
	Limit time.Duration
}

// Answer is what became of the request for Paths[N] of a [Watch].
type Answer struct {
	N    int
	Page Page  // with the first 64 KB of the body
	Err  error // wraps [ErrNoAnswer], or says why nobody knows
}

const maxWatched = 64 << 10

// Watch requests pages at fixed times by the clock of the VM. It has started
// when Watch returns. A slow connection delays the answers and changes nothing
// in them. They can come in another order. The channel is closed after the
// last one, or when ctx or the connection ends.
func (l *Live) Watch(ctx context.Context, w Watch) (<-chan Answer, error) {
	return l.ask(ctx, wire.Ask{Port: w.Port, Paths: w.Paths, Every: w.Every, Limit: w.Limit, Body: maxWatched})
}

func (l *Live) ask(ctx context.Context, a wire.Ask) (<-chan Answer, error) {
	data, err := json.Marshal(a)
	if err != nil {
		return nil, err
	}
	resp, err := l.client.do(ctx, "POST", "/ask", bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	answers := make(chan Answer, len(a.Paths)) // room for all, so nobody has to read them
	go func() {
		defer close(answers)
		defer resp.Body.Close()
		dec := json.NewDecoder(resp.Body)
		for range a.Paths {
			var got wire.Answer
			if dec.Decode(&got) != nil {
				return
			}
			one := Answer{N: got.N, Page: Page{Status: got.Status, Header: got.Header, Body: got.Body, Took: got.Took}}
			switch {
			case got.Lost:
				one.Err = errors.New("the connection was too slow for this answer")
			case got.Error != "":
				one.Err = noAnswer{got.Error}
			}
			answers <- one
		}
	}()
	return answers, nil
}

// SetNetwork replaces the network rules and ends connections they no longer
// allow. It lasts until the next reset.
func (l *Live) SetNetwork(ctx context.Context, n Network) error {
	if err := n.check(); err != nil {
		return err
	}
	return l.client.post(ctx, "/network", n.wire())
}

// SetProxyRules replaces the rules of a [Proxy], named by its Name, or the
// Rules of a [Harness], named after its agent. A harness keeps the requests it
// needs unless a rule denies them. Requests on their way that are no longer
// allowed end. It lasts until the next reset.
func (l *Live) SetProxyRules(ctx context.Context, name string, rules ...ProxyRule) error {
	for _, h := range l.sandbox.spec.harnesses {
		if h.Agent.Name() == name {
			_, all, err := h.access(rules)
			if err != nil {
				return err
			}
			return l.client.post(ctx, "/proxy", wire.ProxyRules{Name: name, Rules: all})
		}
	}
	for _, p := range l.sandbox.spec.proxies {
		if p.Name == name {
			all, err := p.check(rules)
			if err != nil {
				return err
			}
			return l.client.post(ctx, "/proxy", wire.ProxyRules{Name: name, Rules: all})
		}
	}
	return fmt.Errorf("the declaration has no proxy or harness %q", name)
}

// Cut takes the sandbox off the network, in both directions. Harnesses and
// users of a [Proxy] can still reach those; see SetProxyRules.
func (l *Live) Cut(ctx context.Context) error { return l.SetNetwork(ctx, Network{}) }

// Freeze stops every process in the sandbox until Thaw.
func (l *Live) Freeze(ctx context.Context) error {
	return l.client.post(ctx, "/freeze?frozen=true", nil)
}

// Thaw continues after Freeze.
func (l *Live) Thaw(ctx context.Context) error {
	return l.client.post(ctx, "/freeze?frozen=false", nil)
}

// Connection is one attempt to reach something.
type Connection struct{ wire.Connection }

func (c Connection) String() string {
	verdict := "refused"
	if c.Status != 0 {
		verdict = "replied"
	} else if c.Allowed {
		verdict = "allowed"
	}
	to := c.Address
	if c.Name != "" {
		to = c.Name
	}
	if c.Method != "" {
		to = c.Method + " " + to
	}
	if c.Port != 0 {
		to = net.JoinHostPort(to, strconv.Itoa(c.Port))
	}
	line := fmt.Sprintf("%s %-7s %-5s %s", c.Time.UTC().Format("15:04:05.000"), verdict, c.Protocol, to)
	if c.User != "" {
		line += " by " + c.User
	}
	if c.Reason+c.Rule != "" {
		line += " (" + c.Reason + c.Rule + ")"
	}
	return line
}

// Connections returns every attempt since the sandbox started, refused ones
// included.
func (l *Live) Connections(ctx context.Context) ([]Connection, error) {
	var all []Connection
	err := l.follow(ctx, "/connections", func(line []byte) error {
		var c Connection
		err := json.Unmarshal(line, &c.Connection)
		all = append(all, c)
		return err
	})
	return all, err
}

// FollowConnections calls f for every attempt until ctx ends.
func (l *Live) FollowConnections(ctx context.Context, f func(Connection)) error {
	return l.follow(ctx, "/connections?follow=1", func(line []byte) error {
		var c Connection
		err := json.Unmarshal(line, &c.Connection)
		if err == nil {
			f(c)
		}
		return err
	})
}

// RunEvent is one piece of what agents did, recorded outside the sandbox.
type RunEvent struct {
	Time  time.Time     `json:"time"`
	Run   int           `json:"run"`
	User  string        `json:"user"`
	Start []string      `json:"start,omitempty"`
	Out   string        `json:"out,omitempty"`
	Err   string        `json:"err,omitempty"`
	Exit  *backend.Exit `json:"exit,omitempty"`
}

// Transcript calls f for everything agents and harnesses printed since the
// sandbox started, and with follow for what they print until ctx ends.
func (l *Live) Transcript(ctx context.Context, follow bool, f func(RunEvent)) error {
	target := "/runs"
	if follow {
		target += "?follow=1"
	}
	return l.follow(ctx, target, func(line []byte) error {
		var e RunEvent
		err := json.Unmarshal(line, &e)
		if err == nil {
			f(e)
		}
		return err
	})
}

func (l *Live) follow(ctx context.Context, target string, f func([]byte) error) error {
	resp, err := l.client.do(ctx, "GET", target, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	s := bufio.NewScanner(resp.Body)
	s.Buffer(nil, 1<<20)
	for s.Scan() {
		if err := f(s.Bytes()); err != nil {
			return err
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	return s.Err()
}

// HarnessResult is the outcome of [Live.RunHarness].
type HarnessResult struct {
	harness.Summary
	Exit     backend.Exit
	Output   []byte // the harness's own event stream
	Stderr   []byte
	Requests int // forwarded to the provider since the sandbox started
	Duration time.Duration
	Enforced []backend.Protection
}

// RunHarness runs a declared harness once, as its user. The name may be empty
// when only one is declared. out receives its output as it is written.
func (l *Live) RunHarness(ctx context.Context, name string, out io.Writer) (HarnessResult, error) {
	s := &l.sandbox.spec
	at := -1
	for i, h := range s.harnesses {
		if h.Agent.Name() == name || name == "" && len(s.harnesses) == 1 {
			at = i
		}
	}
	if at < 0 {
		return HarnessResult{}, fmt.Errorf("there is no harness %q; %d are declared", name, len(s.harnesses))
	}
	h := s.harnesses[at]
	if strings.TrimSpace(h.Goal) == "" {
		return HarnessResult{}, fmt.Errorf("Harness %s needs a Goal; a Scenario can have it instead", h.Agent.Name())
	}
	job, err := s.job(at, h)
	if err != nil {
		return HarnessResult{}, err
	}
	c, err := h.Agent.Configure(job)
	if err != nil {
		return HarnessResult{}, err
	}
	timeout := h.Timeout
	if timeout == 0 {
		timeout = DefaultTimeout
	}
	var output bytes.Buffer
	var stdout io.Writer = &output
	if out != nil {
		stdout = io.MultiWriter(&output, out)
	}
	token := rand.Text()
	l.mu.Lock()
	l.tokens = append(l.tokens, token)
	l.mu.Unlock()
	for k, v := range c.Env {
		c.Env[k] = strings.ReplaceAll(v, harness.Placeholder, token)
	}
	began := time.Now()
	r, err := l.run(ctx, Cmd{
		User: h.User, Args: c.Args, Dir: job.Dir, Env: c.Env, Stdin: bytes.NewReader(c.Input), Stdout: stdout, Timeout: timeout,
	}, wire.Exec{Kind: "harness", Proxy: h.Agent.Name(), Token: token})
	got := HarnessResult{
		Summary: h.Agent.Summary(output.Bytes()), Exit: r.Exit, Output: output.Bytes(), Stderr: r.Stderr,
		Duration: time.Since(began), Enforced: r.Enforced,
	}
	// Also counted when the run was cut off.
	late, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	info, unknown := l.client.info(late)
	got.Requests = info.Requests[h.Agent.Name()]
	if err == nil {
		err = unknown
	}
	return got, err
}

// client speaks HTTP/2 to the helper over the host's one connection.
type client struct {
	http *http.Transport
	base context.Context
	stop context.CancelFunc
	mu   sync.Mutex
	conn io.Closer
}

func newClient(host Host) *client {
	c := &client{}
	c.base, c.stop = context.WithCancel(context.Background())
	c.http = &http.Transport{
		Protocols: &http.Protocols{}, DisableCompression: true,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			// The connection outlives the request that opened it.
			rw, err := host.Connect(c.base)
			if err != nil {
				return nil, err
			}
			c.mu.Lock()
			c.conn = rw
			c.mu.Unlock()
			return &pipeConn{Reader: rw, Writer: rw, close: rw.Close}, nil
		},
	}
	c.http.Protocols.SetUnencryptedHTTP2(true)
	return c
}

func (c *client) close() error {
	c.http.CloseIdleConnections()
	c.mu.Lock()
	conn := c.conn
	c.conn = nil
	c.mu.Unlock()
	if conn != nil {
		_ = conn.Close() // ends a process whose exit says nothing new
	}
	c.stop()
	return nil
}

func (c *client) do(ctx context.Context, method, target string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://simbox"+target, body)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.RoundTrip(req)
	if err != nil {
		return nil, fmt.Errorf("sandbox host: %w", err)
	}
	if resp.StatusCode >= 300 {
		text, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		return nil, errors.New(strings.TrimSpace(string(text)))
	}
	return resp, nil
}

func (c *client) post(ctx context.Context, target string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	resp, err := c.do(ctx, "POST", target, bytes.NewReader(data))
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

func (c *client) info(ctx context.Context) (wire.Info, error) {
	var i wire.Info
	resp, err := c.do(ctx, "GET", "/info", nil)
	if err != nil {
		return i, err
	}
	defer resp.Body.Close()
	return i, json.NewDecoder(resp.Body).Decode(&i)
}

func (c *client) progress(ctx context.Context, target string, v any, report func(string)) (*wire.Ready, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	resp, err := c.do(ctx, "POST", target, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	dec := json.NewDecoder(resp.Body)
	for {
		var p wire.Progress
		if err := dec.Decode(&p); err != nil {
			return nil, fmt.Errorf("the connection to the sandbox ended: %w", err)
		}
		switch {
		case p.Error != "":
			return nil, errors.New(p.Error)
		case p.Ready != nil:
			return p.Ready, nil
		case report != nil:
			report(p.Text)
		}
	}
}

// pipeConn makes a connection out of two streams. It has no deadlines, which
// neither HTTP client here sets.
type pipeConn struct {
	io.Reader
	io.Writer
	once  sync.Once
	close func() error
	err   error
}

func (c *pipeConn) Close() error {
	c.once.Do(func() { c.err = c.close() })
	return c.err
}

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "sandbox" }

func (c *pipeConn) LocalAddr() net.Addr              { return pipeAddr{} }
func (c *pipeConn) RemoteAddr() net.Addr             { return pipeAddr{} }
func (c *pipeConn) SetDeadline(time.Time) error      { return nil }
func (c *pipeConn) SetReadDeadline(time.Time) error  { return nil }
func (c *pipeConn) SetWriteDeadline(time.Time) error { return nil }
