// Package httpapi exposes the REST API.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"ledgergate/api"
	"ledgergate/internal/merchant"
	"ledgergate/internal/obs"
	"ledgergate/internal/payment"
	"ledgergate/internal/store"
	"ledgergate/internal/webhook"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/time/rate"
)

const maxBody = 64 << 10

type Server struct {
	DB         *pgxpool.Pool
	Merchants  merchant.Service
	Payments   payment.Service
	Webhooks   webhook.Service
	Metrics    *obs.Metrics
	RateLimit  float64
	TrustProxy bool

	byIP, byMerchant, signups limiter
}

// Handler builds the API. dashboard, when given, serves /dashboard/.
func (s *Server) Handler(dashboard http.Handler) http.Handler {
	s.byIP = limiter{limit: rate.Limit(s.RateLimit * 2), burst: int(s.RateLimit * 4)}
	s.byMerchant = limiter{limit: rate.Limit(s.RateLimit), burst: int(s.RateLimit * 2)}
	s.signups = limiter{limit: rate.Every(time.Minute), burst: 5}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", s.ready)
	mux.HandleFunc("GET /openapi.yaml", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		_, _ = w.Write(api.OpenAPI)
	})
	mux.HandleFunc("POST /v1/merchants", s.register)
	s.routes(mux)
	if dashboard != nil {
		mux.Handle("/dashboard/", dashboard)
		mux.Handle("GET /{$}", http.RedirectHandler("/dashboard/", http.StatusSeeOther))
	}
	return s.middleware(mux)
}

// AllowSignup limits account creation per client address.
func (s *Server) AllowSignup(r *http.Request) bool { return s.signups.allow(s.clientIP(r)) }

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	var age *float64
	err := s.DB.QueryRow(ctx, `SELECT (SELECT extract(epoch FROM now() - seen_at)::float8 FROM worker_heartbeat)`).Scan(&age)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "unavailable", "database": "down"})
		return
	}
	worker := "down"
	if age != nil && *age < 30 {
		worker = "up"
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ready", "database": "up", "worker": worker})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (s *Server) middleware(next *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		id := store.NewID("req")
		h := w.Header()
		h.Set("X-Request-Id", id)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		_, route := next.Handler(r)
		if route == "" {
			route = "unmatched"
		}
		defer func() {
			if v := recover(); v != nil {
				slog.ErrorContext(r.Context(), "panic", "request_id", id, "value", v)
				writeError(sw, http.StatusInternalServerError, "internal_error", "internal error")
			}
			s.Metrics.Request(route, sw.status, time.Since(start))
			slog.InfoContext(r.Context(), "request", "request_id", id, "route", route, "status", sw.status,
				"duration_ms", time.Since(start).Milliseconds())
		}()
		if !strings.HasPrefix(r.URL.Path, "/healthz") && !s.byIP.allow(s.clientIP(r)) {
			sw.Header().Set("Retry-After", "1")
			writeError(sw, http.StatusTooManyRequests, "rate_limited", "too many requests")
			return
		}
		r.Body = http.MaxBytesReader(sw, r.Body, maxBody)
		next.ServeHTTP(sw, r)
	})
}

func (s *Server) clientIP(r *http.Request) string {
	// The last entry is the one appended by the trusted reverse proxy, which may add it as
	// a new header line after any sent by the client.
	if forwarded := r.Header.Values("X-Forwarded-For"); s.TrustProxy && len(forwarded) > 0 {
		parts := strings.Split(forwarded[len(forwarded)-1], ",")
		return strings.TrimSpace(parts[len(parts)-1])
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// limiter keeps one token bucket per caller.
// shortcut: held in memory per instance; use a shared store when running several API replicas.
type limiter struct {
	mu      sync.Mutex
	limit   rate.Limit
	burst   int
	buckets map[string]*rate.Limiter
}

func (l *limiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.buckets[key]
	if b == nil {
		if l.buckets == nil || len(l.buckets) >= 10000 {
			l.buckets = map[string]*rate.Limiter{}
		}
		b = rate.NewLimiter(l.limit, l.burst)
		l.buckets[key] = b
	}
	return b.Allow()
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{
		"code": code, "message": message, "request_id": w.Header().Get("X-Request-Id"),
	}})
}

var errBody = &payment.Error{Code: "invalid_request", Message: "the body must be one JSON object with known fields, at most 64 KiB"}

// decode parses a JSON object; an empty body leaves v unchanged.
func decode(body []byte, v any) error {
	if len(body) == 0 {
		return nil
	}
	d := json.NewDecoder(strings.NewReader(string(body)))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return errBody
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return errBody
	}
	return nil
}

// fail maps an error to a response. Unknown errors are logged and hidden from the caller.
func fail(w http.ResponseWriter, r *http.Request, err error) {
	var pe *payment.Error
	switch {
	case errors.As(err, &pe):
		status := map[string]int{"not_found": 404, "invalid_state": 409, "unsupported": 422}[pe.Code]
		if status == 0 {
			status = http.StatusBadRequest
		}
		writeError(w, status, pe.Code, pe.Message)
	case errors.Is(err, merchant.ErrNotFound), errors.Is(err, webhook.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "not found")
	case errors.Is(err, merchant.ErrInvalid), errors.Is(err, webhook.ErrURL):
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
	case errors.Is(err, merchant.ErrKeyLimit), errors.Is(err, merchant.ErrLastKey), errors.Is(err, webhook.ErrLimit):
		writeError(w, http.StatusConflict, "invalid_state", err.Error())
	case BadText(err):
		writeError(w, http.StatusBadRequest, "invalid_request", "text contains characters that cannot be stored")
	default:
		slog.ErrorContext(r.Context(), "request failed", "request_id", w.Header().Get("X-Request-Id"), "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
	}
}

// BadText reports input that PostgreSQL cannot store as text, such as a NUL character.
func BadText(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && (pg.Code == "22021" || pg.Code == "22P05")
}

// UserError reports whether an error's message is safe and meaningful to show to the caller.
func UserError(err error) bool {
	for _, known := range []error{merchant.ErrNotFound, merchant.ErrInvalid, merchant.ErrKeyLimit, merchant.ErrLastKey,
		webhook.ErrNotFound, webhook.ErrURL, webhook.ErrLimit} {
		if errors.Is(err, known) {
			return true
		}
	}
	return false
}
