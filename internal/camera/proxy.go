package camera

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync"
	"time"
)

// Limits for one picture. They protect the sandbox and this computer.
const (
	maxRequests = 300
	maxBytes    = 32 << 20
)

// Dial connects to the port of the sandbox that a view is about.
type Dial func(context.Context) (net.Conn, error)

// proxy is the only way out of the browser. It lets through what is for one
// address, and only while a picture of it is taken.
type proxy struct {
	listener net.Listener
	server   *http.Server

	mu  sync.Mutex
	now *visit
}

// visit is one picture's use of the proxy.
type visit struct {
	host string // localhost:80
	dial Dial
	ctx  context.Context
	end  context.CancelFunc
	http *http.Transport

	mu       sync.Mutex
	requests int
	active   int
	quiet    time.Time // since when nothing is active
	left     int64
	trouble  string // why the page itself could not be had
}

// A page that breaks is nothing to log.
var quiet = log.New(io.Discard, "", 0)

func newProxy() (*proxy, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p := &proxy{listener: l}
	p.server = &http.Server{Handler: p, ReadHeaderTimeout: 10 * time.Second, ErrorLog: quiet}
	go func() { _ = p.server.Serve(l) }()
	return p, nil
}

func (p *proxy) address() string { return p.listener.Addr().String() }

func (p *proxy) close() { _ = p.server.Close() }

// visit opens the way to one address until end is called.
func (p *proxy) visit(ctx context.Context, host string, dial Dial) *visit {
	ctx, cancel := context.WithCancel(ctx)
	v := &visit{host: host, dial: dial, ctx: ctx, end: cancel, left: maxBytes, quiet: time.Now()}
	v.http = &http.Transport{
		DisableCompression: true, DisableKeepAlives: true, ResponseHeaderTimeout: 10 * time.Second,
		DialContext: func(context.Context, string, string) (net.Conn, error) { return v.connect() },
	}
	p.mu.Lock()
	p.now = v
	p.mu.Unlock()
	return v
}

// connect returns a connection that ends with the visit.
func (v *visit) connect() (net.Conn, error) {
	c, err := v.dial(v.ctx)
	if err != nil {
		return nil, err
	}
	context.AfterFunc(v.ctx, func() { c.Close() })
	return c, nil
}

func (v *visit) begin() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.ctx.Err() != nil {
		return v.ctx.Err()
	}
	if v.requests++; v.requests > maxRequests {
		return errors.New("the page made too many requests")
	}
	v.active++
	return nil
}

func (v *visit) done() {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.active--; v.active == 0 {
		v.quiet = time.Now()
	}
}

// idle reports whether nothing was loading for a while.
func (v *visit) idle(during time.Duration) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.active == 0 && time.Since(v.quiet) >= during
}

func (v *visit) problem() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.trouble
}

// take counts what the browser is given.
func (v *visit) take(n int) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.left -= int64(n); v.left < 0 {
		return errors.New("the page is too big")
	}
	return nil
}

func withPort(host, port string) string {
	if _, _, err := net.SplitHostPort(host); err == nil {
		return strings.ToLower(host)
	}
	return strings.ToLower(host) + ":" + port
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	v := p.now
	p.mu.Unlock()
	target := withPort(r.Host, "443")
	if r.Method != http.MethodConnect {
		target = withPort(r.URL.Host, "80")
	}
	if v == nil || target != v.host || r.Method != http.MethodConnect && r.URL.Scheme != "http" {
		if v != nil && r.Header.Get("Sec-Fetch-Dest") == "document" {
			v.fail("the page led to " + target + ", which is not the address of this view")
		}
		http.Error(w, "not the address of this view", http.StatusForbidden)
		return
	}
	if err := v.begin(); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	defer v.done()
	if r.Method == http.MethodConnect { // a WebSocket
		v.join(w)
		return
	}
	forward := httputil.ReverseProxy{
		Transport: v.http, FlushInterval: -1, ErrorLog: quiet,
		Rewrite:        func(q *httputil.ProxyRequest) { q.Out.Host = q.In.Host },
		ModifyResponse: func(a *http.Response) error { a.Body = &counted{a.Body, v}; return nil },
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Header.Get("Sec-Fetch-Dest") == "document" {
				v.fail(reason(err))
			}
			// The browser has to see that nothing answered.
			panic(http.ErrAbortHandler)
		},
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(v.ctx, cancel)()
	forward.ServeHTTP(w, r.WithContext(ctx))
}

func (v *visit) fail(text string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.trouble == "" {
		v.trouble = text
	}
}

// reason shortens an error to what a reader of the results needs.
func reason(err error) string {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "the connection was closed without an answer"
	}
	return strings.TrimSpace(err.Error())
}

func (v *visit) join(w http.ResponseWriter) {
	there, err := v.connect()
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer there.Close()
	here, buffered, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer here.Close()
	defer context.AfterFunc(v.ctx, func() { here.Close() })()
	if _, err := fmt.Fprint(here, "HTTP/1.1 200 OK\r\n\r\n"); err != nil {
		return
	}
	go func() {
		_, _ = io.Copy(there, buffered)
		there.Close()
	}()
	_, _ = io.Copy(here, &counted{there, v})
}

type counted struct {
	io.ReadCloser
	visit *visit
}

func (c *counted) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	if over := c.visit.take(n); over != nil {
		return 0, over
	}
	return n, err
}
