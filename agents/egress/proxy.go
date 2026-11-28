package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"platform/agents/shared/otelx"
	"platform/agents/shared/session"
	"platform/agents/shared/token"
)

// ponytail: responses are buffered in memory up to this size; stream them if tools ever need more
const maxResponse = 10 << 20

// SessionLookup returns the org and configuration of a session.
type SessionLookup func(ctx context.Context, sessionID string) (orgID string, cfg session.Config, err error)

type ProxyConfig struct {
	TokenKey  []byte
	Sessions  SessionLookup
	Certs     *CertCache
	Upstreams map[string]string // host → base URL configured by the operator (e.g. fakeapi.local)
	Transport http.RoundTripper // for hosts the agent chose (SSRF-guarded in production)
	// UpstreamTransport serves the operator's Upstreams mappings, which may
	// legitimately be internal addresses (default: a plain transport).
	UpstreamTransport http.RoundTripper
	Audit             Auditor
	Tracer            trace.Tracer
	// Inject sets credentials on the outbound request; nil = none (Task 7).
	Inject func(ctx context.Context, orgID, host string, out *http.Request) error
}

type proxy struct {
	cfg      ProxyConfig
	client   *http.Client
	upstream *http.Client
}

func NewProxy(cfg ProxyConfig) http.Handler {
	plain := func() http.RoundTripper {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.Proxy = nil
		return t
	}
	if cfg.Transport == nil {
		cfg.Transport = plain()
	}
	if cfg.UpstreamTransport == nil {
		cfg.UpstreamTransport = plain()
	}
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if cfg.Tracer == nil {
		cfg.Tracer = otel.Tracer("egress")
	}
	return &proxy{cfg: cfg,
		client:   &http.Client{Transport: cfg.Transport, CheckRedirect: noRedirect},
		upstream: &http.Client{Transport: cfg.UpstreamTransport, CheckRedirect: noRedirect},
	}
}

// errRefused marks outbound failures the proxy reports as a policy decision.
type errRefused struct {
	status   int
	decision string
	msg      string
}

func (e *errRefused) Error() string { return e.msg }

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	sid, err := p.authenticate(r)
	var org string
	var cfg session.Config
	if err == nil {
		org, cfg, err = p.cfg.Sessions(r.Context(), sid)
	}
	if err != nil {
		p.cfg.Audit.Record(r.Context(), AuditEntry{Method: r.Method, Host: r.Host, Decision: "denied_token",
			Status: http.StatusProxyAuthRequired})
		w.Header().Set("Proxy-Authenticate", `Basic realm="egress"`)
		http.Error(w, "proxy authentication required", http.StatusProxyAuthRequired)
		return
	}
	if r.Method == http.MethodConnect {
		p.tunnel(w, r, sid, org, cfg)
		return
	}
	// absolute-form plain HTTP request
	resp := p.handle(r.Context(), r, sid, org, cfg)
	for k, vs := range resp.Header {
		w.Header()[k] = vs
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// authenticate accepts the sandbox token as Proxy-Authorization Basic
// (password = token, how HTTPS_PROXY=http://sbx:<token>@egress works) or Bearer.
func (p *proxy) authenticate(r *http.Request) (string, error) {
	h := r.Header.Get("Proxy-Authorization")
	tok := ""
	if b, ok := strings.CutPrefix(h, "Basic "); ok {
		raw, err := base64.StdEncoding.DecodeString(b)
		if err != nil {
			return "", token.ErrBadToken
		}
		_, tok, _ = strings.Cut(string(raw), ":")
	} else if b, ok := strings.CutPrefix(h, "Bearer "); ok {
		tok = b
	}
	if tok == "" {
		return "", token.ErrBadToken
	}
	return token.Verify(p.cfg.TokenKey, tok, time.Now())
}

// tunnel answers CONNECT, terminates TLS with a leaf for the CONNECT host and
// serves the inner HTTP/1.1 requests one by one.
func (p *proxy) tunnel(w http.ResponseWriter, r *http.Request, sid, org string, cfg session.Config) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking unsupported", http.StatusInternalServerError)
		return
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	target := r.Host
	host, _, err := net.SplitHostPort(target)
	if err != nil {
		host = target
	}
	tlsConn := tls.Server(conn, &tls.Config{
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"http/1.1"},
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return p.cfg.Certs.For(host) // the CONNECT target decides, never the SNI
		},
	})
	defer tlsConn.Close()
	if err := tlsConn.HandshakeContext(r.Context()); err != nil {
		slog.Warn("egress: TLS handshake failed", "host", host, "err", err)
		return
	}
	br := bufio.NewReader(tlsConn)
	for {
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		req.URL.Scheme, req.URL.Host = "https", target
		resp := p.handle(context.WithoutCancel(r.Context()), req, sid, org, cfg)
		if err := resp.Write(tlsConn); err != nil || req.Close {
			return
		}
	}
}

func hostOf(req *http.Request) string {
	h := req.URL.Host
	if h == "" {
		h = req.Host
	}
	return strings.ToLower(stripPort(h))
}

var hopByHop = map[string]bool{"Connection": true, "Keep-Alive": true, "Proxy-Authorization": true,
	"Proxy-Authenticate": true, "Proxy-Connection": true, "Te": true, "Trailer": true, "Transfer-Encoding": true, "Upgrade": true}

func copyHeaders(dst, src http.Header) {
	for k, vs := range src {
		if !hopByHop[http.CanonicalHeaderKey(k)] {
			dst[k] = append([]string(nil), vs...)
		}
	}
}

func textResponse(status int, msg string) *http.Response {
	body, _ := json.Marshal(map[string]string{"error": msg})
	return &http.Response{StatusCode: status, ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body))}
}

// handle applies the session policy to one inner request and forwards it.
func (p *proxy) handle(ctx context.Context, req *http.Request, sid, org string, cfg session.Config) *http.Response {
	start := time.Now()
	host := hostOf(req)
	ctx = otel.GetTextMapPropagator().Extract(ctx, propagation.HeaderCarrier(req.Header))
	if !trace.SpanContextFromContext(ctx).IsValid() {
		ctx = propagation.TraceContext{}.Extract(ctx, propagation.HeaderCarrier(req.Header))
	}
	ctx, span := p.cfg.Tracer.Start(ctx, "egress "+req.Method+" "+host, trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.String(otelx.SpanType, otelx.HTTP), attribute.String("http.request.method", req.Method),
			attribute.String("server.address", host), attribute.String("url.path", req.URL.Path)))
	defer span.End()
	entry := AuditEntry{SessionID: sid, Method: req.Method, Host: host, Path: req.URL.Path}
	finish := func(resp *http.Response, decision string, bytes int64) *http.Response {
		entry.Status, entry.Decision, entry.Bytes, entry.Duration = resp.StatusCode, decision, bytes, time.Since(start)
		span.SetAttributes(attribute.Int("http.response.status_code", resp.StatusCode), attribute.String("egress.decision", decision))
		p.cfg.Audit.Record(ctx, entry)
		return resp
	}
	if !Allowed(cfg.Allow, req.Method, host, req.URL.Path) {
		return finish(textResponse(http.StatusForbidden, "request not allowed by this session's egress policy"), "denied_allowlist", 0)
	}
	base, mapped := p.cfg.Upstreams[host]
	if !mapped {
		base = "https://" + req.URL.Host
	}
	out, err := http.NewRequestWithContext(ctx, req.Method, strings.TrimSuffix(base, "/")+req.URL.RequestURI(), req.Body)
	if err != nil {
		return finish(textResponse(http.StatusBadRequest, "invalid request"), "upstream_error", 0)
	}
	copyHeaders(out.Header, req.Header)
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(out.Header))
	if p.cfg.Inject != nil {
		if err := p.cfg.Inject(ctx, org, host, out); err != nil {
			var refused *errRefused
			if errors.As(err, &refused) {
				return finish(textResponse(refused.status, refused.msg), refused.decision, 0)
			}
			return finish(textResponse(http.StatusServiceUnavailable, "credentials unavailable"), "vault_unavailable", 0)
		}
	}
	client := p.client
	if mapped {
		client = p.upstream
	}
	resp, err := client.Do(out)
	if err != nil {
		var refused *errRefused
		if errors.As(err, &refused) {
			return finish(textResponse(refused.status, refused.msg), refused.decision, 0)
		}
		slog.Warn("egress: upstream failed", "host", host, "err", err)
		return finish(textResponse(http.StatusBadGateway, "upstream unreachable"), "upstream_error", 0)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(body) > maxResponse {
		return finish(textResponse(http.StatusBadGateway, "upstream response too large or broken"), "upstream_error", 0)
	}
	relay := &http.Response{StatusCode: resp.StatusCode, ProtoMajor: 1, ProtoMinor: 1, Header: http.Header{},
		Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body))}
	copyHeaders(relay.Header, resp.Header)
	return finish(relay, "allowed", int64(len(body)))
}
