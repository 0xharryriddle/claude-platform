package l7

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// Gateway proxies Messages API routes to its pool.
type Gateway struct {
	Pool           *Pool
	Transport      http.RoundTripper
	RequestTimeout time.Duration // default 10 min

	once     sync.Once
	proxy    *httputil.ReverseProxy
	inflight atomic.Int64
	bytes    atomic.Int64
	host     string
}

// NewTransport dials backends over unencrypted HTTP/2 (many streams per
// connection), connect timeout 2 s, response-header timeout 30 s.
func NewTransport() *http.Transport {
	var p http.Protocols
	p.SetUnencryptedHTTP2(true)
	return &http.Transport{
		Protocols:             &p,
		DialContext:           (&net.Dialer{Timeout: 2 * time.Second}).DialContext,
		ResponseHeaderTimeout: 30 * time.Second,
		IdleConnTimeout:       90 * time.Second,
	}
}

// Inflight returns the requests being proxied now.
func (g *Gateway) Inflight() int64 { return g.inflight.Load() }

// BytesSent returns the response bytes written to clients.
func (g *Gateway) BytesSent() int64 { return g.bytes.Load() }

type ctxKey struct{}

// attempt carries the chosen backend and its outcome through the proxy.
type attempt struct {
	backend *Backend
	failed  bool
}

func (g *Gateway) init() {
	g.host, _ = os.Hostname()
	if g.RequestTimeout == 0 {
		g.RequestTimeout = 10 * time.Minute
	}
	g.proxy = &httputil.ReverseProxy{
		Transport:     g.Transport,
		FlushInterval: -1, // stream every write (SSE)
		Rewrite: func(pr *httputil.ProxyRequest) {
			a := pr.In.Context().Value(ctxKey{}).(*attempt)
			pr.SetURL(a.backend.URL)
			pr.SetXForwarded()
			injectHeaders(pr.Out.Header)
		},
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode >= 500 {
				resp.Request.Context().Value(ctxKey{}).(*attempt).failed = true
			}
			resp.Header.Set("x-l7", g.host)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			a := r.Context().Value(ctxKey{}).(*attempt)
			if errors.Is(err, context.Canceled) {
				return // the client went away: not the backend's fault
			}
			a.failed = true
			var ne net.Error
			if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
				writeError(w, http.StatusGatewayTimeout, "api_error", "upstream timed out")
				return
			}
			writeError(w, http.StatusBadGateway, "api_error", "upstream unavailable")
		},
	}
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.once.Do(g.init)
	if !(r.Method == http.MethodPost && r.URL.Path == "/v1/messages") &&
		!(r.Method == http.MethodGet && r.URL.Path == "/v1/models") {
		writeError(w, http.StatusNotFound, "not_found_error", "unknown route")
		return
	}
	b, release, err := g.Pool.Acquire()
	if err != nil {
		w.Header().Set("retry-after", "1")
		writeError(w, http.StatusServiceUnavailable, "overloaded_error", "no healthy backend")
		return
	}
	g.inflight.Add(1)
	defer g.inflight.Add(-1)
	a := &attempt{backend: b}
	// Deferred: ReverseProxy panics with http.ErrAbortHandler when the client
	// goes away mid-stream, and the backend's load must still drop.
	defer func() { release(!a.failed) }()
	ctx, cancel := context.WithTimeout(context.WithValue(r.Context(), ctxKey{}, a), g.RequestTimeout)
	defer cancel()
	g.proxy.ServeHTTP(&countingWriter{ResponseWriter: w, n: &g.bytes}, r.WithContext(ctx))
}

// countingWriter counts response bytes; Unwrap keeps Flush working through
// http.ResponseController.
type countingWriter struct {
	http.ResponseWriter
	n *atomic.Int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.ResponseWriter.Write(p)
	c.n.Add(int64(n))
	return n, err
}

func (c *countingWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }
