package camera

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"
)

const (
	loadTimeout  = 5 * time.Second
	settleLimit  = time.Second
	settleQuiet  = 100 * time.Millisecond
	shotTimeout  = 10 * time.Second
	startTimeout = 30 * time.Second
	quality      = 80
)

// Camera is a browser that was seen to keep to its limits.
type Camera struct {
	browser *chrome
	proxy   *proxy
	agent   string // what the browser calls itself
}

// View is a page to take pictures of.
type View struct {
	Address       string // http://localhost, with a port and path
	Width, Height int
	Dial          Dial
}

// Shot is a picture, or why there is none.
type Shot struct {
	Time   time.Time
	Status int    // of the page
	Detail string // why there is no image
	Image  []byte // WebP
}

// Host returns the host and port of an address that can be watched.
func Host(address string) (string, error) {
	u, err := url.Parse(address)
	if err != nil {
		return "", err
	}
	if u.Scheme != "http" || u.Hostname() != "localhost" || u.User != nil || u.Fragment != "" {
		return "", fmt.Errorf("the address of a view starts with http://localhost, not %q", address)
	}
	return net.JoinHostPort("localhost", cmp.Or(u.Port(), "80")), nil
}

// Open starts a browser with an empty profile and makes sure that a page
// cannot use it to reach anything else.
func Open(ctx context.Context, program string) (*Camera, error) {
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	p, err := newProxy()
	if err != nil {
		return nil, err
	}
	b, err := start(program, p.address())
	if err != nil {
		p.close()
		return nil, err
	}
	c := &Camera{browser: b, proxy: p}
	var version struct{ Product, UserAgent string }
	if err = b.call(ctx, "", "Browser.getVersion", nil, &version); err == nil {
		c.agent = strings.ReplaceAll(version.UserAgent, "HeadlessChrome", "Chrome")
		err = c.prove(ctx)
	}
	if err != nil {
		return nil, errors.Join(err, c.Close())
	}
	return c, nil
}

// Close ends the browser and deletes its profile.
func (c *Camera) Close() error {
	c.proxy.close()
	return c.browser.close()
}

// tab is a page in a context of its own: no cookies, cache or service workers
// of an earlier one.
type tab struct {
	c       *Camera
	context string
	target  string
	session string
	events  chan event
}

func (c *Camera) tab(ctx context.Context, width, height int) (_ *tab, err error) {
	b := c.browser
	t := &tab{c: c, events: make(chan event, 1024)}
	var made struct{ BrowserContextID, TargetID, SessionID string }
	if err := b.call(ctx, "", "Target.createBrowserContext", map[string]any{"disposeOnDetach": true}, &made); err != nil {
		return nil, err
	}
	t.context = made.BrowserContextID
	defer func() {
		if err != nil {
			t.close()
		}
	}()
	if err := b.call(ctx, "", "Browser.setDownloadBehavior", map[string]any{"behavior": "deny", "browserContextId": t.context}, nil); err != nil {
		return nil, err
	}
	if err := b.call(ctx, "", "Target.createTarget", map[string]any{"url": "about:blank", "browserContextId": t.context, "width": width, "height": height}, &made); err != nil {
		return nil, err
	}
	t.target = made.TargetID
	if err := b.call(ctx, "", "Target.attachToTarget", map[string]any{"targetId": t.target, "flatten": true}, &made); err != nil {
		return nil, err
	}
	t.session = made.SessionID
	b.on(t.session, func(e event) {
		select {
		case t.events <- e:
		default: // a page that floods us loses its own events
		}
	})
	for _, step := range []struct {
		method string
		params any
	}{
		{"Page.enable", nil},
		{"Network.enable", nil},
		{"Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": height, "deviceScaleFactor": 1, "mobile": false}},
		{"Emulation.setUserAgentOverride", map[string]any{"userAgent": c.agent}},
		{"Emulation.setEmulatedMedia", map[string]any{"features": []any{map[string]any{"name": "prefers-reduced-motion", "value": "reduce"}}}},
	} {
		if err := t.call(ctx, step.method, step.params, nil); err != nil {
			return nil, err
		}
	}
	return t, nil
}

func (t *tab) call(ctx context.Context, method string, params, into any) error {
	return t.c.browser.call(ctx, t.session, method, params, into)
}

func (t *tab) close() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	t.c.browser.on(t.session, nil)
	_ = t.c.browser.call(ctx, "", "Target.disposeBrowserContext", map[string]any{"browserContextId": t.context}, nil)
}

// opened is what became of a navigation.
type opened struct {
	status int
	failed string
	loaded bool
}

// open goes to an address and waits until the page has loaded, or for as long
// as ctx allows.
func (t *tab) open(ctx context.Context, address string) (o opened, err error) {
	var nav struct{ FrameID, LoaderID, ErrorText string }
	if err := t.call(ctx, "Page.navigate", map[string]any{"url": address}, &nav); err != nil {
		return o, err
	}
	if nav.ErrorText != "" {
		o.failed = nav.ErrorText
		return o, nil
	}
	for {
		select {
		case <-ctx.Done():
			return o, nil
		case <-t.c.browser.gone:
			return o, t.c.browser.broken(errors.New("while a page was loading"))
		case e := <-t.events:
			if o.see(e, nav.FrameID); o.loaded || o.failed != "" {
				return o, nil
			}
			if e.Method == "Page.javascriptDialogOpening" { // it would wait for an answer
				_ = t.call(ctx, "Page.handleJavaScriptDialog", map[string]any{"accept": false}, nil)
			}
		}
	}
}

func (o *opened) see(e event, main string) {
	var p struct {
		Type, FrameID string
		Response      struct{ Status int }
		Frame         struct{ ID, ParentID, UnreachableURL string }
	}
	_ = json.Unmarshal(e.Params, &p)
	switch e.Method {
	case "Network.responseReceived":
		if p.Type == "Document" && p.FrameID == main {
			o.status = p.Response.Status
		}
	case "Page.frameNavigated":
		if p.Frame.ID == main && p.Frame.UnreachableURL != "" {
			o.failed = "it led to a page that did not open"
		}
	case "Page.loadEventFired":
		o.loaded = true
	}
}

// Shoot takes a picture of a view as somebody who comes to it now would see
// it. An error means that the camera is broken; a page that is broken is a
// result.
func (c *Camera) Shoot(ctx context.Context, view View) (Shot, error) {
	host, err := Host(view.Address)
	if err != nil {
		return Shot{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, shotTimeout)
	defer cancel()
	t, err := c.tab(ctx, view.Width, view.Height)
	if err != nil {
		return Shot{}, err
	}
	defer t.close()
	v := c.proxy.visit(ctx, host, view.Dial)
	defer v.end()

	loading, stop := context.WithTimeout(ctx, loadTimeout)
	defer stop()
	o, err := t.open(loading, view.Address)
	none := func(why string) (Shot, error) {
		return Shot{Time: time.Now(), Detail: cmp.Or(v.problem(), why)}, nil
	}
	switch {
	case !c.browser.alive():
		return Shot{}, err
	case ctx.Err() == nil && loading.Err() != nil && o.status == 0:
		return none(fmt.Sprintf("no answer within %s", loadTimeout))
	case err != nil:
		return none("the page did not open: " + err.Error())
	case o.failed != "" || v.problem() != "":
		return none(o.failed)
	}
	// Give a page that draws itself with JavaScript a moment.
	for end := time.Now().Add(settleLimit); !v.idle(settleQuiet) && time.Now().Before(end) && ctx.Err() == nil; {
		time.Sleep(20 * time.Millisecond)
	}
	var picture struct{ Data []byte }
	s := Shot{Time: time.Now(), Status: o.status}
	if err := t.call(ctx, "Page.captureScreenshot", map[string]any{"format": "webp", "quality": quality}, &picture); err != nil {
		if !c.browser.alive() {
			return Shot{}, err
		}
		return none("the page could not be drawn in time")
	}
	if v.problem() != "" { // it went elsewhere by itself
		return none("")
	}
	s.Image = picture.Data
	return s, nil
}
