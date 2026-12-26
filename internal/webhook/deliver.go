package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"syscall"
	"time"

	"ledgergate/internal/store"

	"github.com/jackc/pgx/v5"
)

const (
	maxBackoff = time.Hour
	// lease keeps other workers away from a delivery while it is being sent.
	lease = time.Minute
)

// reserved lists ranges that netip counts as global unicast but that are not public
// destinations, or that embed an IPv4 address a translator would forward to.
var reserved = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // carrier-grade NAT
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"), // benchmarking
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"), // NAT64
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2002::/16"), // 6to4
}

func blockedAddress(ip string) bool {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return true
	}
	addr = addr.Unmap()
	return !addr.IsGlobalUnicast() || addr.IsPrivate() ||
		slices.ContainsFunc(reserved, func(p netip.Prefix) bool { return p.Contains(addr) })
}

// NewClient returns an HTTP client that never follows redirects and, unless allowPrivate is
// set, refuses non-public addresses at dial time, which also defeats DNS rebinding.
func NewClient(allowPrivate bool) *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	if !allowPrivate {
		dialer.Control = func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil || blockedAddress(host) {
				return errors.New("destination address is not allowed")
			}
			return nil
		}
	}
	return &http.Client{
		Timeout:       10 * time.Second,
		Transport:     &http.Transport{DialContext: dialer.DialContext, MaxIdleConnsPerHost: 2},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Backoff doubles the base delay after every attempt, with up to 50% jitter.
func Backoff(base time.Duration, attempt int) time.Duration {
	d := base
	for i := 1; i < attempt && d < maxBackoff; i++ {
		d *= 2
	}
	d = min(d, maxBackoff)
	return d + rand.N(d/2+1) // #nosec G404 -- jitter, not a secret
}

type Dispatcher struct {
	Service     Service
	Client      *http.Client
	BaseDelay   time.Duration
	MaxAttempts int
	Observe     func(outcome string, d time.Duration)
}

type job struct {
	id         int64
	attempts   int
	endpointID string
	url        string
	secret     []byte
	previous   []byte
	event      Event
}

// DeliverOne sends the next due delivery and reports whether there was one.
func (d Dispatcher) DeliverOne(ctx context.Context) (bool, error) {
	var j job
	db := d.Service.DB
	err := store.Tx(ctx, db, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			SELECT d.id, d.attempts, w.id, w.url, w.secret,
			       CASE WHEN w.previous_until > now() THEN w.previous_secret END,
			       e.id, e.type, e.created_at, e.data
			FROM webhook_deliveries d
			JOIN webhook_endpoints w ON w.id = d.endpoint_id
			JOIN events e ON e.id = d.event_id
			WHERE d.status = 'pending' AND d.next_attempt_at <= now()
			ORDER BY d.next_attempt_at
			LIMIT 1 FOR UPDATE OF d SKIP LOCKED`).Scan(&j.id, &j.attempts, &j.endpointID, &j.url, &j.secret,
			&j.previous, &j.event.ID, &j.event.Type, &j.event.CreatedAt, &j.event.Data)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE webhook_deliveries SET next_attempt_at = now() + $2::interval WHERE id = $1`,
			j.id, lease)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	start := time.Now()
	code, sendErr := d.send(ctx, j)
	elapsed := time.Since(start)

	attempt := j.attempts + 1
	status, message, outcome := "succeeded", "", "succeeded"
	var delay time.Duration
	if sendErr != nil {
		message, outcome = sendErr.Error(), "retried"
		status, delay = "pending", Backoff(d.BaseDelay, attempt)
		if attempt >= d.MaxAttempts {
			status, outcome = "failed", "failed"
			slog.WarnContext(ctx, "webhook delivery gave up", "delivery", j.id, "event", j.event.ID, "error", message)
		}
	}
	if d.Observe != nil {
		d.Observe(outcome, elapsed)
	}
	return true, store.Tx(ctx, db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO webhook_attempts (delivery_id, status_code, error, duration_ms)
			VALUES ($1, $2, $3, $4)`, j.id, code, message, elapsed.Milliseconds()); err != nil {
			return err
		}
		// An endpoint disabled while sending keeps its failed status.
		_, err := tx.Exec(ctx, `UPDATE webhook_deliveries
			SET status = $2, attempts = $3, next_attempt_at = now() + $4::interval
			WHERE id = $1 AND status = 'pending'`, j.id, status, attempt, delay)
		return err
	})
}

// publicError hides transport details: merchants see delivery history, and resolver or dial
// errors would reveal internal addresses.
func publicError(err error) error {
	var timeout net.Error
	if errors.As(err, &timeout) && timeout.Timeout() {
		return errors.New("request timed out")
	}
	return errors.New("connection failed")
}

func (d Dispatcher) send(ctx context.Context, j job) (int, error) {
	body, err := json.Marshal(j.event)
	if err != nil {
		return 0, err
	}
	var secrets []string
	for _, sealed := range [][]byte{j.secret, j.previous} {
		if sealed == nil {
			continue
		}
		secret, err := d.Service.open(sealed, j.endpointID)
		if err != nil {
			return 0, errors.New("signing secret unavailable")
		}
		secrets = append(secrets, secret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, j.url, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "LedgerGate-Webhooks/1")
	req.Header.Set(SignatureHeader, Sign(body, time.Now(), secrets...))
	resp, err := d.Client.Do(req)
	if err != nil {
		return 0, publicError(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp.StatusCode, fmt.Errorf("endpoint returned %d", resp.StatusCode)
	}
	return resp.StatusCode, nil
}
