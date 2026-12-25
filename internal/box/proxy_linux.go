package box

import (
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"example.com/simulation-go/internal/wire"
)

// proxy stands for a model provider inside the sandbox. It adds the key, which
// never enters the sandbox, and forwards only what a harness needs.
type proxy struct {
	wire.Proxy
	log     *feed
	forward *httputil.ReverseProxy
	used    atomic.Int64
}

func newProxy(p wire.Proxy, log *feed) *proxy {
	x := &proxy{Proxy: p, log: log}
	upstream, err := url.Parse(p.Upstream)
	x.forward = &httputil.ReverseProxy{
		FlushInterval: -1,
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(upstream)
			for _, h := range []string{"Authorization", "X-Api-Key", "Cookie"} {
				r.Out.Header.Del(h)
			}
			r.Out.Header.Set(p.Header, p.Prefix+p.Key)
		},
		ModifyResponse: func(r *http.Response) error {
			r.Header.Del("Set-Cookie")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			http.Error(w, "the provider cannot be reached: "+err.Error(), http.StatusBadGateway)
		},
	}
	if err != nil {
		x.forward = nil
	}
	return x
}

func (x *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c := wire.Connection{Time: time.Now(), Protocol: "model", Name: strings.TrimPrefix(strings.TrimPrefix(x.Upstream, "https://"), "http://") + r.URL.Path}
	refuse := func(reason string) {
		c.Reason = reason
		x.log.add(c)
		http.Error(w, reason, http.StatusForbidden)
	}
	switch {
	case x.forward == nil || x.Key == "":
		refuse("no key was given for this provider")
	case !slices.Contains(x.Paths, r.URL.Path):
		refuse("this path is not forwarded")
	case x.used.Add(1) > int64(x.Requests):
		refuse("the request limit of this run is used up")
	default:
		c.Allowed = true
		x.log.add(c)
		x.forward.ServeHTTP(w, r)
	}
}
