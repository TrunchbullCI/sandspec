package sim

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"time"

	"github.com/TrunchbullCI/sandspec/internal/camera"
	"github.com/TrunchbullCI/sandspec/sandbox"
)

// View is a web page in the sandbox to film while a [Scenario] is played, for
// people who look at the results. The grader does not see the pictures, and a
// camera that fails does not change the attempt.
//
// Filming loads the page about once a second, and those requests are real. Do
// not film a site that counts visits, limits requests, writes when a page is
// loaded or is graded from its access log.
//
// The page opens in the Google Chrome or Chromium of the computer that runs
// this program. An agent may have made that page, so the browser gets an empty
// profile and can reach only the host and port of Address. A test page has to
// confirm that before each attempt is filmed; otherwise there is no film and
// [Recording] says why. What remains is a mistake in Chrome itself.
//
// A [Dynamic] scenario needs the [WallClock] for it.
type View struct {
	Name string // lowercase letters, digits and dashes
	// Address is http://localhost/ or another port or path there. The port
	// has to be in Network.Open.
	Address string
	// Width and Height are the size of the window: 1280 x 800 by default.
	Width, Height int
}

// Recording is what was filmed in an attempt.
type Recording struct {
	// Status is "complete", "truncated" when a limit was reached and the rest
	// is missing, or "failed" when the camera broke or was not used.
	Status string
	Error  string // why it failed
	// Pictures has one for each change of a view. No secrets are removed from
	// images.
	Pictures []Picture
}

// Picture is how a view looked from Time until its next one.
type Picture struct {
	Time   time.Time
	View   string // its Name
	Status int    // the HTTP status of the page
	// Image is a WebP image, or empty when there was nothing to see. Detail
	// says why.
	Image         []byte
	Width, Height int
	Detail        string
}

// Limits of the film of one attempt.
const (
	filmEvery    = time.Second
	filmImages   = 200
	filmBytes    = 10 << 20
	filmPictures = 2000
	filmEnd      = 10 * time.Second // for the last pictures
)

func (v View) size() (width, height int) {
	return cmp.Or(v.Width, 1280), cmp.Or(v.Height, 800)
}

func (v View) port() (int, error) {
	host, err := camera.Host(v.Address)
	if err != nil {
		return 0, err
	}
	_, port, _ := net.SplitHostPort(host)
	return strconv.Atoi(port)
}

func (s Scenario) checkViews() (errs []error) {
	fail := func(v View, format string, args ...any) {
		errs = append(errs, fmt.Errorf("view %q: "+format, append([]any{v.Name}, args...)...))
	}
	if len(s.Views) > 4 {
		fail(s.Views[4], "there can be 4 views")
	}
	seen := map[string]bool{}
	for _, v := range s.Views {
		if !contenderRE.MatchString(v.Name) || seen[v.Name] {
			fail(v, "it needs a name of its own, of lowercase letters, digits and single dashes")
		}
		seen[v.Name] = true
		if w, h := v.size(); w < 100 || h < 100 || w > 2560 || h > 2560 {
			fail(v, "Width and Height go from 100 to 2560")
		}
		port, err := v.port()
		if err != nil {
			fail(v, "%w", err)
		} else if s.Sandbox != nil && !slices.Contains(s.Sandbox.OpenPorts(), port) {
			fail(v, "port %d is not in Network.Open", port)
		}
	}
	return errs
}

// film records the views of one attempt.
type film struct {
	views  []View
	camera chan *camera.Camera // nil when there is none
	err    error               // why, set before that

	stop context.CancelFunc
	done chan struct{}
	rec  Recording
}

// newFilm starts a browser, which takes a few seconds.
func newFilm(ctx context.Context, s Scenario) *film {
	if len(s.Views) == 0 {
		return nil
	}
	f := &film{views: s.Views, camera: make(chan *camera.Camera, 1)}
	if d, ok := s.Mode.(Dynamic); ok && d.withDefaults().Clock != (WallClock{}) {
		f.err = errors.New("the sandbox is paused while agents think, and cannot show a page then; views need the WallClock")
		f.camera <- nil
		return f
	}
	go func() {
		program, err := camera.Find()
		var c *camera.Camera
		if err == nil {
			c, err = camera.Open(ctx, program)
		}
		f.err = err
		f.camera <- c
	}()
	return f
}

// start films until end is called.
func (f *film) start(ctx context.Context, live *sandbox.Live) {
	if f == nil || f.done != nil {
		return
	}
	playing, stop := context.WithCancel(ctx)
	f.stop, f.done = stop, make(chan struct{})
	c := <-f.camera
	if c == nil {
		f.rec = Recording{Status: "failed", Error: f.err.Error()}
		close(f.done)
		return
	}
	go func() {
		defer close(f.done)
		defer c.Close()
		f.roll(ctx, playing, c, live)
	}()
}

// ready waits until the browser can film, or cannot.
func (f *film) ready() {
	if f != nil {
		f.camera <- <-f.camera
	}
}

func (f *film) roll(ctx, playing context.Context, c *camera.Camera, live *sandbox.Live) {
	f.rec.Status = "complete"
	// The last pictures show how the agent left things. They do not hold up
	// the grader.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(playing, func() { time.AfterFunc(filmEnd, cancel) })()
	last, images, bytes := map[string]string{}, map[string]bool{}, 0
	for tick := time.NewTicker(filmEvery); ; {
		final := playing.Err() != nil
		for _, v := range f.views {
			port, _ := v.port()
			width, height := v.size()
			shot, err := c.Shoot(ctx, camera.View{Address: v.Address, Width: width, Height: height, Dial: func(ctx context.Context) (net.Conn, error) {
				return live.Dial(ctx, port)
			}})
			if ctx.Err() != nil {
				f.rec.Status = "truncated"
				return
			}
			if err != nil {
				f.rec.Status, f.rec.Error = "failed", err.Error()
				return
			}
			sum := sha256.Sum256(shot.Image)
			image := hex.EncodeToString(sum[:])
			look := fmt.Sprint(shot.Status, image, shot.Detail)
			if look == last[v.Name] {
				continue
			}
			last[v.Name] = look
			if len(shot.Image) > 0 && !images[image] {
				images[image] = true
				bytes += len(shot.Image)
			}
			if len(images) > filmImages || bytes > filmBytes || len(f.rec.Pictures) >= filmPictures {
				f.rec.Status = "truncated"
				return
			}
			f.rec.Pictures = append(f.rec.Pictures, Picture{
				Time: shot.Time, View: v.Name, Status: shot.Status, Image: shot.Image, Width: width, Height: height, Detail: shot.Detail,
			})
		}
		if final {
			return
		}
		select {
		case <-tick.C:
		case <-playing.Done():
		}
	}
}

// end takes the last pictures. It does not wait for them.
func (f *film) end() {
	if f != nil && f.stop != nil {
		f.stop()
	}
}

// developed returns what was filmed, or nil if play never began.
func (f *film) developed() *Recording {
	if f == nil {
		return nil
	}
	if f.done == nil {
		if c := <-f.camera; c != nil {
			c.Close()
		}
		return nil
	}
	f.end()
	<-f.done
	return &f.rec
}
