package l7

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"regexp"
)

var traceparentRE = regexp.MustCompile(`^00-([0-9a-f]{32})-[0-9a-f]{16}-([0-9a-f]{2})$`)

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// injectHeaders adds a request-id when absent and continues (or starts) a W3C
// trace: same trace id, new span id for this hop.
func injectHeaders(h http.Header) {
	if h.Get("request-id") == "" {
		h.Set("request-id", "req_"+randHex(12))
	}
	if m := traceparentRE.FindStringSubmatch(h.Get("traceparent")); m != nil {
		h.Set("traceparent", "00-"+m[1]+"-"+randHex(8)+"-"+m[2])
	} else {
		h.Set("traceparent", "00-"+randHex(16)+"-"+randHex(8)+"-01")
	}
}
