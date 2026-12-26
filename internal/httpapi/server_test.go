package httpapi

import (
	"net/http/httptest"
	"testing"

	"golang.org/x/time/rate"
)

func TestClientIP(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "192.0.2.1:1234"
	// The client's own header line comes first; the proxy adds the last one.
	r.Header.Add("X-Forwarded-For", "203.0.113.66")
	r.Header.Add("X-Forwarded-For", "198.51.100.7")

	if got := (&Server{}).clientIP(r); got != "192.0.2.1" {
		t.Errorf("untrusted proxy: %s", got)
	}
	if got := (&Server{TrustProxy: true}).clientIP(r); got != "198.51.100.7" {
		t.Errorf("trusted proxy: %s", got)
	}
}

func TestLimiterIsPerKey(t *testing.T) {
	l := limiter{limit: rate.Limit(0.001), burst: 1}
	if !l.allow("a") || l.allow("a") || !l.allow("b") {
		t.Error("limit is not per key")
	}
}
