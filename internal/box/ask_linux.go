package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TrunchbullCI/sandspec/internal/wire"
)

const (
	// maxAsked is how many requests of one Ask may wait for the server at once.
	maxAsked = 64
	// maxHeader is what the header of an answer may have, in bytes.
	maxHeader = 64 << 10
)

// ask makes requests to a web server in the sandbox, on this machine's clock.
// Answers are kept until the connection takes them, so a slow connection does
// not change them. What this machine is too busy to do counts as no answer.
func (d *daemon) ask(w http.ResponseWriter, r *http.Request) {
	var a wire.Ask
	err := json.NewDecoder(r.Body).Decode(&a)
	s, runErr := d.current()
	if err = errors.Join(err, runErr); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusOK)
	w.(http.Flusher).Flush()
	start := time.Now()

	answers := make(chan wire.Answer, len(a.Paths)) // room for all, so nothing waits for the connection
	var held atomic.Int64
	keep := func(one wire.Answer) {
		if held.Add(weight(one)) > maxFeed {
			held.Add(-weight(one))
			one = wire.Answer{N: one.N, Lost: true}
		}
		answers <- one
	}
	go func() {
		defer close(answers)
		var work sync.WaitGroup
		defer work.Wait()
		slots := make(chan struct{}, maxAsked)
		for n, path := range a.Paths {
			due := start.Add(time.Duration(n+1) * a.Every)
			if !sleepUntil(r.Context(), due) {
				return
			}
			if a.Every > 0 && time.Since(due) >= a.Every {
				keep(wire.Answer{N: n, Error: "the machine was too busy to ask"})
				continue
			}
			select {
			case slots <- struct{}{}:
			default:
				keep(wire.Answer{N: n, Error: "too many requests have no answer yet"})
				continue
			}
			work.Go(func() {
				one := s.fetch(r.Context(), a, path)
				one.N = n
				<-slots
				keep(one)
			})
		}
	}()
	out := newStream(w)
	for one := range answers {
		out.send(one)
		held.Add(-weight(one))
	}
}

func weight(a wire.Answer) int64 {
	n := len(a.Body)
	for k, v := range a.Header {
		n += len(k) + len(strings.Join(v, ""))
	}
	return int64(n)
}

func sleepUntil(ctx context.Context, t time.Time) bool {
	timer := time.NewTimer(time.Until(t))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}

// fetch requests one page. The time is what a client next to the sandbox sees.
func (s *system) fetch(ctx context.Context, a wire.Ask, path string) (got wire.Answer) {
	cause := fmt.Errorf("no answer within %s", a.Limit)
	if a.Limit > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, a.Limit, cause)
		defer cancel()
	}
	began := time.Now()
	defer func() { got.Took = time.Since(began) }()
	fail := func(err error) wire.Answer {
		if errors.Is(context.Cause(ctx), cause) {
			err = cause
		}
		return wire.Answer{Error: err.Error()}
	}
	t := &http.Transport{DisableKeepAlives: true, MaxResponseHeaderBytes: maxHeader, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return s.gateway.connect(ctx, a.Port)
	}}
	defer t.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, "GET", "http://"+s.plan.Name+path, nil)
	if err != nil {
		return fail(err)
	}
	resp, err := t.RoundTrip(req)
	if err != nil {
		return fail(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(a.Body)))
	if err != nil {
		return fail(err)
	}
	return wire.Answer{Status: resp.StatusCode, Header: resp.Header, Body: body}
}
