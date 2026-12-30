// Package camera takes pictures of a web page in a sandbox. It uses the Chrome
// of the computer it runs on. An agent made the page, so the page is treated
// as hostile.
package camera

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Variable names a Chrome that is not in one of the usual places.
const Variable = "SIMBOX_CHROME"

var errMissing = errors.New("Google Chrome is not installed on this computer. " + map[string]string{
	"darwin": "Install it from https://www.google.com/chrome or with \"brew install --cask google-chrome\"",
	"linux":  "Install the package google-chrome-stable from https://www.google.com/chrome, or chromium from your distribution",
}[runtime.GOOS] + ", or name another Chrome or Chromium in " + Variable)

// Find returns the program to use.
func Find() (string, error) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return "", errors.New("views can be filmed on macOS and Linux only")
	}
	if name := os.Getenv(Variable); name != "" {
		found, err := exec.LookPath(name)
		if err != nil {
			return "", fmt.Errorf("%s: %w", Variable, err)
		}
		return found, nil
	}
	names := []string{"google-chrome-stable", "google-chrome", "chromium", "chromium-browser", "chrome-headless-shell"}
	if runtime.GOOS == "darwin" {
		home, _ := os.UserHomeDir()
		for _, dir := range []string{"/Applications", filepath.Join(home, "Applications")} {
			names = append(names, dir+"/Google Chrome.app/Contents/MacOS/Google Chrome", dir+"/Chromium.app/Contents/MacOS/Chromium")
		}
	}
	for _, name := range names {
		if found, err := exec.LookPath(name); err == nil {
			return found, nil
		}
	}
	return "", errMissing
}

// chrome is a running browser. It is controlled through two pipes, which no
// page can reach, and it ends when they are closed.
type chrome struct {
	cmd  *exec.Cmd
	dir  string // its home and profile, removed at the end
	in   *os.File
	out  *os.File
	text *tail
	gone chan struct{} // closed when its answers end

	mu      sync.Mutex
	last    int
	waiting map[int]chan reply
	events  map[string]func(event) // by session
}

type reply struct {
	Result json.RawMessage
	Error  *struct{ Message string }
}

type event struct {
	Method string
	Params json.RawMessage
}

// start runs a browser whose requests can only go to a proxy.
func start(program, proxy string) (c *chrome, err error) {
	dir, err := os.MkdirTemp("", "sandspec-view-")
	if err != nil {
		return nil, err
	}
	c = &chrome{dir: dir, gone: make(chan struct{}), text: &tail{}, waiting: map[int]chan reply{}, events: map[string]func(event){}}
	defer func() {
		if err != nil {
			os.RemoveAll(dir)
		}
	}()
	c.cmd = exec.Command(program,
		"--headless", "--remote-debugging-pipe", "--user-data-dir="+filepath.Join(dir, "profile"),
		"--proxy-server=http://"+proxy, "--proxy-bypass-list=<-loopback>",
		// Names are for the proxy to look up. Nothing else may ask for one.
		"--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1", "--disable-quic", "--dns-prefetch-disable",
		"--force-webrtc-ip-handling-policy=disable_non_proxied_udp", "--webrtc-ip-handling-policy=disable_non_proxied_udp",
		"--block-new-web-contents", "--deny-permission-prompts", "--disable-extensions", "--disable-plugins", "--disable-file-system",
		"--disable-background-networking", "--disable-component-update", "--disable-default-apps", "--disable-sync", "--disable-domain-reliability",
		"--disable-client-side-phishing-detection", "--disable-breakpad", "--disable-crash-reporter", "--no-first-run", "--no-default-browser-check",
		"--no-pings", "--mute-audio", "--hide-scrollbars", "--force-color-profile=srgb",
		"--password-store=basic", "--use-mock-keychain", "--js-flags=--max-old-space-size=256", "about:blank")
	// The environment has API keys in it, so it gets one of its own.
	c.cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "TMPDIR=" + dir, "XDG_CONFIG_HOME=" + dir, "XDG_CACHE_HOME=" + dir, "XDG_RUNTIME_DIR=" + dir, "LANG=en_US.UTF-8"}
	c.cmd.Dir = dir
	c.cmd.Stderr = c.text
	c.cmd.WaitDelay = time.Second
	theirIn, in, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	out, theirOut, err := os.Pipe()
	if err != nil {
		return nil, errors.Join(err, theirIn.Close(), in.Close())
	}
	c.in, c.out = in, out
	c.cmd.ExtraFiles = []*os.File{theirIn, theirOut} // as 3 and 4
	ownGroup(c.cmd)
	err = c.cmd.Start()
	theirIn.Close()
	theirOut.Close()
	if err != nil {
		in.Close()
		out.Close()
		return nil, err
	}
	go c.read()
	return c, nil
}

func (c *chrome) read() {
	defer close(c.gone)
	r := bufio.NewReaderSize(c.out, 1<<20)
	for {
		line, err := r.ReadBytes(0)
		if err != nil {
			return
		}
		var m struct {
			ID        int
			SessionID string
			reply
			event
		}
		if json.Unmarshal(line[:len(line)-1], &m) != nil {
			continue
		}
		c.mu.Lock()
		if m.ID != 0 {
			if ch := c.waiting[m.ID]; ch != nil {
				delete(c.waiting, m.ID)
				ch <- m.reply
			}
			c.mu.Unlock()
			continue
		}
		f := c.events[m.SessionID]
		c.mu.Unlock()
		if f != nil {
			f(m.event)
		}
	}
}

// call sends a command of the DevTools protocol.
func (c *chrome) call(ctx context.Context, session, method string, params, into any) error {
	ch := make(chan reply, 1)
	c.mu.Lock()
	c.last++
	id := c.last
	c.waiting[id] = ch
	message := map[string]any{"id": id, "method": method}
	if params != nil {
		message["params"] = params
	}
	if session != "" {
		message["sessionId"] = session
	}
	data, err := json.Marshal(message)
	if err == nil {
		_, err = c.in.Write(append(data, 0))
	}
	c.mu.Unlock()
	if err != nil {
		return c.broken(err)
	}
	select {
	case r := <-ch:
		if r.Error != nil {
			return fmt.Errorf("%s: %s", method, r.Error.Message)
		}
		if into != nil {
			return json.Unmarshal(r.Result, into)
		}
		return nil
	case <-c.gone:
		return c.broken(io.EOF)
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.waiting, id)
		c.mu.Unlock()
		return fmt.Errorf("%s: %w", method, ctx.Err())
	}
}

var errGone = errors.New("the browser ended")

func (c *chrome) broken(err error) error {
	if text := c.text.String(); text != "" {
		return fmt.Errorf("%w: %s", errGone, text)
	}
	return fmt.Errorf("%w: %w", errGone, err)
}

func (c *chrome) alive() bool {
	select {
	case <-c.gone:
		return false
	default:
		return true
	}
}

func (c *chrome) on(session string, f func(event)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if f == nil {
		delete(c.events, session)
		return
	}
	c.events[session] = f
}

// close ends the browser and removes everything it wrote.
func (c *chrome) close() error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = c.call(ctx, "", "Browser.close", nil, nil)
	c.in.Close()
	ended := make(chan struct{})
	go func() { _ = c.cmd.Wait(); close(ended) }()
	select {
	case <-ended:
	case <-time.After(3 * time.Second):
	}
	killGroup(c.cmd)
	<-ended
	c.out.Close()
	var err error
	for range 20 { // a helper process may still be writing
		if err = os.RemoveAll(c.dir); err == nil {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return err
}

// tail keeps the end of what a browser prints.
type tail struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	t.buf = t.buf[max(0, len(t.buf)-600):]
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(bytes.ToValidUTF8(t.buf, []byte("?"))))
}
