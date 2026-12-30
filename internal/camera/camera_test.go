package camera

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// browser returns the installed Chrome, started through a script that drops or
// adds flags.
func browser(t *testing.T, drop, add string) string {
	t.Helper()
	program, err := Find()
	if err != nil && os.Getenv("CI") != "" {
		t.Fatal(err)
	} else if err != nil {
		t.Skip(err)
	}
	if drop == "" && add == "" {
		return program
	}
	text := `#!/bin/bash
keep=()
for a in "$@"; do
	case "$a" in DROP) ;; *) keep+=("$a") ;; esac
done
exec PROGRAM ADD "${keep[@]}"
`
	if drop == "" {
		drop = "nothing"
	}
	text = strings.NewReplacer("DROP", drop, "PROGRAM", fmt.Sprintf("%q", program), "ADD", add).Replace(text)
	script := filepath.Join(t.TempDir(), "chrome")
	if err := os.WriteFile(script, []byte(text), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

// The page that tries to get out does get out of a browser that lets it.
func TestLeakyBrowserIsRefused(t *testing.T) {
	for name, c := range map[string]struct{ drop, add, want string }{
		"WebRTC":         {"--force-webrtc*|--webrtc*", "", "over UDP"},
		"no proxy":       {"--proxy-*", "", "did not open a test page"},
		"no sandbox":     {"", "--no-sandbox", "--no-sandbox"},
		"no origins":     {"", "--disable-web-security", "--disable-web-security"},
		"a control port": {"", "--remote-debugging-port=0", "--remote-debugging-port"},
		"not a browser":  {"", "--version", "the browser ended"},
	} {
		t.Run(name, func(t *testing.T) {
			c2, err := Open(t.Context(), browser(t, c.drop, c.add))
			if err == nil {
				c2.Close()
				t.Fatal("it was accepted")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("got %v, want %q", err, c.want)
			}
		})
	}
}

func TestShoot(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-not-for-the-browser")
	program := browser(t, "", "")
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Errorf("a page reached %s", r.URL) }))
	defer elsewhere.Close()
	visits := make(chan string, 1000)
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		visits <- r.URL.Path + " " + r.UserAgent()
		html := func(status int, text string) {
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(status)
			fmt.Fprint(w, "<!doctype html><body>", text)
		}
		switch r.URL.Path {
		case "/fine":
			html(200, "fine")
		case "/broken":
			html(502, "broken")
		case "/script":
			html(200, "<script>fetch('/late').then(r => r.text()).then(t => document.body.append(t))</script>")
		case "/late":
			time.Sleep(300 * time.Millisecond)
			fmt.Fprint(w, "late")
		case "/late-by-hand":
			html(200, "<script></script>late")
		case "/again":
			if _, err := r.Cookie("seen"); err == nil {
				html(200, "you were here before")
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "seen", Value: "1"})
			html(200, "<script>localStorage.n = 1 + +(localStorage.n || 0); document.body.append(localStorage.n)</script>")
		case "/redirect":
			http.Redirect(w, r, elsewhere.URL+"/redirect", http.StatusFound)
		case "/leaves":
			html(200, "<script>location = '"+elsewhere.URL+"/leaves'</script>")
		case "/embeds":
			html(200, "fine<img hidden src='"+elsewhere.URL+"/embeds'><script>new WebSocket('"+strings.Replace(elsewhere.URL, "http", "ws", 1)+"')</script>")
		case "/alerts":
			html(200, "<script>alert(1); confirm(2); onbeforeunload = () => 'stay'</script>fine")
		case "/spins":
			html(200, "<script>for (;;) {}</script>")
		case "/silent":
			<-r.Context().Done()
		case "/big":
			w.Header().Set("Content-Type", "text/html")
			for line := strings.Repeat("x", 1<<16); r.Context().Err() == nil; {
				if _, err := fmt.Fprint(w, line); err != nil {
					return
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer page.Close()
	c, err := Open(t.Context(), program)
	if err != nil {
		t.Fatal(err)
	}
	if env := strings.Join(c.browser.cmd.Env, "\n"); strings.Contains(env, "sk-not") {
		t.Error("the browser has an API key")
	}
	dir := c.browser.dir
	shoot := func(path string) Shot {
		t.Helper()
		began := time.Now()
		s, err := c.Shoot(t.Context(), View{Address: "http://localhost" + path, Width: 640, Height: 400, Dial: func(ctx context.Context) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", page.Listener.Addr().String())
		}})
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		t.Logf("%s: %d, %d bytes, %q, %s", path, s.Status, len(s.Image), s.Detail, time.Since(began).Round(time.Millisecond))
		if (len(s.Image) == 0) == (s.Detail == "") {
			t.Errorf("%s: it needs an image or a reason", path)
		}
		return s
	}
	fine := shoot("/fine")
	if fine.Status != 200 || string(fine.Image[:4]) != "RIFF" {
		t.Errorf("%+v", fine)
	}
	if first := <-visits; strings.Contains(first, "Headless") {
		t.Errorf("the page can tell that it is filmed: %s", first)
	}
	if s := shoot("/broken"); s.Status != 502 || len(s.Image) == 0 {
		t.Errorf("an error page: %+v", s)
	}
	if a, b := shoot("/script"), shoot("/late-by-hand"); !slices.Equal(a.Image, b.Image) {
		t.Error("the picture was taken before the page had drawn itself")
	}
	if a, b := shoot("/again"), shoot("/again"); !slices.Equal(a.Image, b.Image) {
		t.Error("the browser remembers an earlier picture")
	}
	for path, want := range map[string]string{
		"/redirect": "the page led to 127.0.0.1", "/leaves": "the page led to 127.0.0.1", "/silent": "no answer within 5s", "/spins": "",
	} {
		if s := shoot(path); len(s.Image) != 0 || !strings.Contains(s.Detail, want) {
			t.Errorf("%s: %q", path, s.Detail)
		}
	}
	for _, path := range []string{"/embeds", "/alerts", "/fine"} {
		if s := shoot(path); !slices.Equal(s.Image, fine.Image) {
			t.Errorf("%s does not look the same", path)
		}
	}
	shoot("/big")
	page.Listener.Close()
	if s := shoot("/fine"); !strings.Contains(s.Detail, "connection refused") {
		t.Errorf("nobody answers: %q", s.Detail)
	}
	if err := c.Close(); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the profile is still there: %v", err)
	}
	if _, err := c.Shoot(t.Context(), View{Address: "http://localhost/fine", Width: 640, Height: 400}); err == nil {
		t.Error("a closed camera took a picture")
	}
}

// A page that the browser cannot set up is an error, and the next one works.
func TestTabThatFails(t *testing.T) {
	program, err := Find()
	if err != nil {
		t.Skip(err)
	}
	c, err := Open(t.Context(), program)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if made, err := c.tab(t.Context(), -1, 600); err == nil {
		made.close()
		t.Error("a page of an impossible size was made")
	}
	made, err := c.tab(t.Context(), 800, 600)
	if err != nil {
		t.Fatal(err)
	}
	made.close()
}

// A process that is not confined yet gets a moment, and no more than that.
func TestConfinedInTime(t *testing.T) {
	open := func() error { return confined(t.Context(), os.Getpid()) }
	if open() == nil {
		t.Skip("this test runs with a system call filter of its own")
	}
	if err := within(t.Context(), 50*time.Millisecond, open); err == nil {
		t.Error("a process that never gets its limits was accepted")
	}
	asked := 0
	if err := within(t.Context(), 10*time.Second, func() error {
		if asked++; asked < 4 {
			return open()
		}
		return nil
	}); err != nil || asked != 4 {
		t.Errorf("asked %d times, %v", asked, err)
	}
}

func TestHost(t *testing.T) {
	for address, want := range map[string]string{
		"http://localhost": "localhost:80", "http://localhost:8080/a?b=c": "localhost:8080",
		"https://localhost/": "", "http://example.com/": "", "http://127.0.0.1/": "", "file:///etc/passwd": "", "http://localhost@example.com/": "",
		"http://a:b@localhost/": "", "localhost": "", "": "",
	} {
		if got, err := Host(address); got != want || (err == nil) != (want != "") {
			t.Errorf("%s: %q, %v", address, got, err)
		}
	}
}

func TestMissing(t *testing.T) {
	t.Setenv(Variable, "/nowhere/chrome")
	if _, err := Find(); err == nil || !strings.Contains(err.Error(), Variable) {
		t.Errorf("got %v", err)
	}
}
