package l7

import (
	"net/http"
	"regexp"
	"testing"
)

func TestInjectHeaders(t *testing.T) {
	h := http.Header{}
	injectHeaders(h)
	if !regexp.MustCompile(`^req_[0-9a-f]{24}$`).MatchString(h.Get("request-id")) {
		t.Errorf("request-id %q", h.Get("request-id"))
	}
	tp := regexp.MustCompile(`^00-([0-9a-f]{32})-([0-9a-f]{16})-01$`)
	m := tp.FindStringSubmatch(h.Get("traceparent"))
	if m == nil {
		t.Fatalf("traceparent %q", h.Get("traceparent"))
	}

	h2 := http.Header{"Request-Id": {"req_given"}, "Traceparent": {"00-" + m[1] + "-" + m[2] + "-01"}}
	injectHeaders(h2)
	m2 := tp.FindStringSubmatch(h2.Get("traceparent"))
	if h2.Get("request-id") != "req_given" {
		t.Error("existing request-id replaced")
	}
	if m2 == nil || m2[1] != m[1] || m2[2] == m[2] {
		t.Errorf("traceparent %q: want same trace id, new span id", h2.Get("traceparent"))
	}

	h3 := http.Header{"Traceparent": {"garbage"}}
	injectHeaders(h3)
	if tp.FindStringSubmatch(h3.Get("traceparent")) == nil {
		t.Errorf("invalid traceparent not replaced: %q", h3.Get("traceparent"))
	}
}
