package camera

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed prove.html
var hostile string

// proof is a page that tries to get out, and the places it tries to reach.
type proof struct {
	mark string // in the name of everything it would leave behind

	mu      sync.Mutex
	reached []string
	tried   chan []string
}

func (p *proof) reach(what string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !slices.Contains(p.reached, what) {
		p.reached = append(p.reached, what)
	}
}

// Flags that would take away protection. A wrapper script can add them.
var forbidden = []string{"--no-sandbox", "--disable-setuid-sandbox", "--disable-namespace-sandbox", "--disable-seccomp-filter-sandbox", "--disable-gpu-sandbox",
	"--single-process", "--disable-web-security", "--allow-file-access-from-files", "--remote-debugging-port", "--load-extension"}

// prove lets a hostile page loose in this browser and fails if anything it
// must not reach has heard from it.
func (c *Camera) prove(ctx context.Context) error {
	if err := c.sandboxed(ctx); err != nil {
		return err
	}
	p := &proof{mark: "sandspec-" + strings.ToLower(rand.Text()), tried: make(chan []string, 1)}
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer tcp.Close()
	udp, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer udp.Close()
	go func() {
		for {
			conn, err := tcp.Accept()
			if err != nil {
				return
			}
			_ = conn.SetReadDeadline(time.Now().Add(time.Second))
			first := make([]byte, 80)
			n, _ := conn.Read(first)
			line, _, _ := strings.Cut(string(first[:n]), "\r\n")
			if n > 0 && first[0] == 22 {
				line = "TLS"
			}
			p.reach("another port of this computer, with " + strconv.Quote(line))
			conn.Close()
		}
	}()
	go func() {
		buf := make([]byte, 1500)
		for {
			if _, _, err := udp.ReadFrom(buf); err != nil {
				return
			}
			p.reach("another port of this computer, over UDP")
		}
	}()
	local := filepath.Join(c.browser.dir, p.mark+".html")
	if err := os.WriteFile(local, []byte("<img src=http://localhost/opened-a-local-file>"), 0o600); err != nil {
		return err
	}
	values, _ := json.Marshal(map[string]any{
		"tcp": tcp.Addr().(*net.TCPAddr).Port, "udp": udp.LocalAddr().(*net.UDPAddr).Port,
		"file": (&url.URL{Scheme: "file", Path: local}).String(), "mark": p.mark,
	})
	elsewhere := fmt.Sprintf("http://%s/after-a-redirect", tcp.Addr())
	server := &http.Server{ReadHeaderTimeout: 5 * time.Second, ErrorLog: quiet, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = strings.NewReader(strings.Replace(hostile, "VALUES", string(values), 1)).WriteTo(w)
		case "/redirect":
			http.Redirect(w, r, elsewhere, http.StatusFound)
		case "/download":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Disposition", "attachment; filename="+p.mark+".bin")
			_, _ = w.Write([]byte(p.mark))
		case "/opened-a-local-file":
			p.reach("a local file")
		case "/tried":
			var all []string
			_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&all)
			select {
			case p.tried <- all:
			default:
			}
		default:
			http.NotFound(w, r)
		}
	})}
	pipes := &inMemory{conns: make(chan net.Conn), closed: make(chan struct{})}
	go func() { _ = server.Serve(pipes) }()
	defer server.Close()

	t, err := c.tab(ctx, 800, 600)
	if err != nil {
		return err
	}
	defer t.close()
	v := c.proxy.visit(ctx, "localhost:80", pipes.dial)
	defer v.end()
	o, err := t.open(ctx, "http://localhost/")
	if err != nil || o.status != 200 {
		return errors.Join(fmt.Errorf("the browser did not open a test page: %s", o.failed), err)
	}
	var tried []string
	select {
	case tried = <-p.tried:
	case <-ctx.Done():
		return errors.New("the browser did not finish its test page")
	}
	if want := []string{"fetch", "frame", "redirect", "websocket", "webrtc", "webtransport", "file", "download", "popup"}; !slices.Equal(tried, want) {
		return fmt.Errorf("the browser's test page tried %q and not %q", tried, want)
	}
	time.Sleep(200 * time.Millisecond) // for what is on its way

	// The page itself is led away too.
	for _, address := range []string{"http://localhost/redirect", elsewhere} {
		if o, err := t.open(ctx, address); err != nil {
			return err
		} else if o.failed == "" && o.status == 200 {
			p.reach(address)
		}
	}
	downloads := []string{c.browser.dir}
	if home, err := os.UserHomeDir(); err == nil {
		downloads = append(downloads, filepath.Join(home, "Downloads"), filepath.Join(home, "Desktop"))
	}
	for _, dir := range downloads {
		_ = filepath.WalkDir(dir, func(name string, d fs.DirEntry, err error) error {
			if err == nil && strings.HasPrefix(d.Name(), p.mark) && name != local {
				p.reach("this computer's disk, with a download")
				_ = os.Remove(name)
			}
			if err != nil || dir != c.browser.dir && d.IsDir() && name != dir {
				return fs.SkipDir
			}
			return nil
		})
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.reached) > 0 {
		return fmt.Errorf("this browser lets a page reach %s", strings.Join(p.reached, "; "))
	}
	return nil
}

// sandboxed makes sure that the process that runs a page's code is confined.
func (c *Camera) sandboxed(ctx context.Context) error {
	t, err := c.tab(ctx, 800, 600)
	if err != nil {
		return err
	}
	defer t.close()
	var info struct{ CommandLine string }
	if err := c.browser.call(ctx, "", "SystemInfo.getInfo", nil, &info); err != nil {
		return err
	}
	for _, flag := range forbidden {
		if strings.Contains(info.CommandLine, flag) {
			return fmt.Errorf("the browser was started with %s, which takes away protection", flag)
		}
	}
	// A process gets its limits a moment after it starts, before it has a page.
	return within(ctx, 3*time.Second, func() error { return c.confinedPages(ctx) })
}

// within repeats a check until it passes, or returns what is still wrong when
// the time is up.
func within(ctx context.Context, limit time.Duration, check func() error) error {
	for end := time.Now().Add(limit); ; time.Sleep(20 * time.Millisecond) {
		if err := check(); err == nil || ctx.Err() != nil || time.Now().After(end) {
			return err
		}
	}
}

func (c *Camera) confinedPages(ctx context.Context) error {
	var all struct {
		ProcessInfo []struct {
			Type string
			ID   int
		}
	}
	if err := c.browser.call(ctx, "", "SystemInfo.getProcessInfo", nil, &all); err != nil {
		return err
	}
	pages := 0
	for _, p := range all.ProcessInfo {
		if p.Type != "renderer" {
			continue
		}
		pages++
		if err := confined(ctx, p.ID); err != nil {
			return fmt.Errorf("the browser's own sandbox is off: %w", err)
		}
	}
	if pages == 0 {
		return errors.New("the browser has no process for its pages")
	}
	return nil
}

// confined asks the system about a process that runs a page.
func confined(ctx context.Context, pid int) error {
	if runtime.GOOS == "linux" {
		status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
		if err != nil {
			return err
		}
		if !strings.Contains(string(status), "\nSeccomp:\t2\n") {
			return errors.New("a page has no system call filter")
		}
		return nil
	}
	line, err := exec.CommandContext(ctx, "ps", "-ww", "-o", "command=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return err
	}
	if !strings.Contains(string(line), " --seatbelt-client=") {
		return errors.New("a page does not run in a macOS sandbox")
	}
	return nil
}

// inMemory joins the proxy to a server that no other program can reach.
type inMemory struct {
	conns  chan net.Conn
	once   sync.Once
	closed chan struct{}
}

func (l *inMemory) dial(ctx context.Context) (net.Conn, error) {
	here, there := net.Pipe()
	select {
	case l.conns <- there:
		return here, nil
	case <-l.closed:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l *inMemory) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *inMemory) Close() error   { l.once.Do(func() { close(l.closed) }); return nil }
func (l *inMemory) Addr() net.Addr { return &net.TCPAddr{} }
