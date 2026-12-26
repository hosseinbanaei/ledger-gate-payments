// Package webhook records events and delivers them, signed, to merchant endpoints.
package webhook

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"time"

	"ledgergate/internal/store"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const maxEndpoints = 5

var (
	ErrURL      = errors.New("url must be a public https URL without credentials")
	ErrLimit    = errors.New("webhook endpoint limit reached")
	ErrNotFound = errors.New("not found")
)

type Event struct {
	ID        string          `json:"id"`
	Type      string          `json:"type"`
	CreatedAt time.Time       `json:"created_at"`
	Data      json.RawMessage `json:"data"`
}

type Endpoint struct {
	ID            string     `json:"id"`
	URL           string     `json:"url"`
	Enabled       bool       `json:"enabled"`
	PreviousUntil *time.Time `json:"previous_secret_expires_at,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
}

type Attempt struct {
	StatusCode  int       `json:"status_code"`
	Error       string    `json:"error,omitempty"`
	DurationMS  int       `json:"duration_ms"`
	AttemptedAt time.Time `json:"attempted_at"`
}

type Delivery struct {
	ID            int64     `json:"id"`
	EventID       string    `json:"event_id"`
	EventType     string    `json:"event_type"`
	EndpointID    string    `json:"endpoint_id"`
	Status        string    `json:"status"`
	Attempts      int       `json:"attempts"`
	Replay        bool      `json:"replay"`
	NextAttemptAt time.Time `json:"next_attempt_at"`
	CreatedAt     time.Time `json:"created_at"`
	History       []Attempt `json:"history" db:"-"`
}

type Service struct {
	DB *pgxpool.Pool
	// Cipher encrypts signing secrets at rest; see NewCipher.
	Cipher cipher.AEAD
	// AllowPrivate permits http and private addresses, for local development only.
	AllowPrivate bool
}

// NewCipher builds AES-256-GCM from a 32 byte key.
func NewCipher(key []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, errors.New("secret key must be 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

// Emit stores an event and queues it for every enabled endpoint. It runs in the transaction
// of the state change it describes, so neither can exist without the other.
func Emit(ctx context.Context, tx pgx.Tx, merchantID, eventType string, data any) error {
	payload, err := json.Marshal(data)
	if err != nil {
		return err
	}
	id := store.NewID("evt")
	if _, err := tx.Exec(ctx, `INSERT INTO events (id, merchant_id, type, data) VALUES ($1, $2, $3, $4)`,
		id, merchantID, eventType, payload); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO webhook_deliveries (event_id, endpoint_id)
		SELECT $1, id FROM webhook_endpoints WHERE merchant_id = $2 AND enabled`, id, merchantID)
	return err
}

func (s Service) validateURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 2000 || u.Host == "" || u.User != nil {
		return ErrURL
	}
	if u.Scheme == "https" || (s.AllowPrivate && u.Scheme == "http") {
		if addr, err := netip.ParseAddr(u.Hostname()); err == nil && !s.AllowPrivate && blockedAddress(addr.String()) {
			return ErrURL
		}
		return nil
	}
	return ErrURL
}

func newSecret() string { return "whsec_" + rand.Text() + rand.Text() }

// Create registers an endpoint and returns its signing secret, shown only once.
// A non-empty secret fixes the value, which the local demo receiver needs.
func (s Service) Create(ctx context.Context, merchantID, actor, rawURL, secret string) (e Endpoint, out string, err error) {
	if err := s.validateURL(rawURL); err != nil {
		return e, "", err
	}
	if secret == "" {
		secret = newSecret()
	}
	e = Endpoint{ID: store.NewID("we"), URL: rawURL, Enabled: true}
	err = store.Tx(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM merchants WHERE id = $1 FOR UPDATE`, merchantID); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM webhook_endpoints WHERE merchant_id = $1 AND enabled`,
			merchantID).Scan(&n); err != nil {
			return err
		}
		if n >= maxEndpoints {
			return ErrLimit
		}
		if err := tx.QueryRow(ctx, `INSERT INTO webhook_endpoints (id, merchant_id, url, secret)
			VALUES ($1, $2, $3, $4) RETURNING created_at`,
			e.ID, merchantID, e.URL, s.seal(secret, e.ID)).Scan(&e.CreatedAt); err != nil {
			return err
		}
		return store.Audit(ctx, tx, merchantID, actor, "webhook.created", e.ID)
	})
	return e, secret, err
}

func (s Service) seal(secret, endpointID string) []byte {
	// #nosec G407 -- the AEAD generates a random nonce itself; the caller passes none.
	return s.Cipher.Seal(nil, nil, []byte(secret), []byte(endpointID))
}

func (s Service) open(sealed []byte, endpointID string) (string, error) {
	plain, err := s.Cipher.Open(nil, nil, sealed, []byte(endpointID))
	if err != nil {
		return "", fmt.Errorf("decrypt secret of %s: %w", endpointID, err)
	}
	return string(plain), nil
}

// Rotate replaces the secret. Deliveries are signed with both secrets for the overlap period.
func (s Service) Rotate(ctx context.Context, merchantID, actor, id string, overlap time.Duration) (string, error) {
	secret := newSecret()
	err := store.Tx(ctx, s.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE webhook_endpoints
			SET previous_secret = secret, previous_until = now() + $4::interval, secret = $3
			WHERE id = $1 AND merchant_id = $2 AND enabled`, id, merchantID, s.seal(secret, id), overlap)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return store.Audit(ctx, tx, merchantID, actor, "webhook.secret_rotated", id)
	})
	if err != nil {
		return "", err
	}
	return secret, nil
}

// Disable stops deliveries. The endpoint stays for its delivery history.
func (s Service) Disable(ctx context.Context, merchantID, actor, id string) error {
	return store.Tx(ctx, s.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE webhook_endpoints SET enabled = false WHERE id = $1 AND merchant_id = $2`,
			id, merchantID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		if _, err := tx.Exec(ctx, `UPDATE webhook_deliveries SET status = 'failed'
			WHERE endpoint_id = $1 AND status = 'pending'`, id); err != nil {
			return err
		}
		return store.Audit(ctx, tx, merchantID, actor, "webhook.disabled", id)
	})
}

func (s Service) Endpoints(ctx context.Context, merchantID string) ([]Endpoint, error) {
	rows, err := s.DB.Query(ctx, `SELECT id, url, enabled, previous_until, created_at FROM webhook_endpoints
		WHERE merchant_id = $1 ORDER BY created_at DESC LIMIT 50`, merchantID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Endpoint])
}

func (s Service) Events(ctx context.Context, merchantID string) ([]Event, error) {
	rows, err := s.DB.Query(ctx, `SELECT id, type, created_at, data FROM events
		WHERE merchant_id = $1 ORDER BY created_at DESC LIMIT 100`, merchantID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Event])
}

// Replay queues an existing event again. It keeps its ID so receivers can deduplicate.
func (s Service) Replay(ctx context.Context, merchantID, actor, eventID string) (queued int64, err error) {
	err = store.Tx(ctx, s.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO webhook_deliveries (event_id, endpoint_id, replay)
			SELECT e.id, w.id, true FROM events e JOIN webhook_endpoints w ON w.merchant_id = e.merchant_id
			WHERE e.id = $1 AND e.merchant_id = $2 AND w.enabled`, eventID, merchantID)
		if err != nil {
			return err
		}
		if queued = tag.RowsAffected(); queued == 0 {
			return ErrNotFound
		}
		return store.Audit(ctx, tx, merchantID, actor, "event.replayed", eventID)
	})
	return queued, err
}

func (s Service) Deliveries(ctx context.Context, merchantID string) ([]Delivery, error) {
	rows, err := s.DB.Query(ctx, `SELECT d.id, d.event_id, e.type, d.endpoint_id, d.status, d.attempts, d.replay,
		d.next_attempt_at, d.created_at
		FROM webhook_deliveries d JOIN events e ON e.id = d.event_id
		WHERE e.merchant_id = $1 ORDER BY d.id DESC LIMIT 50`, merchantID)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByName[deliveryRow])
	if err != nil {
		return nil, err
	}
	deliveries := make([]Delivery, len(out))
	index := map[int64]int{}
	ids := make([]int64, len(out))
	for i, r := range out {
		deliveries[i] = Delivery{r.ID, r.EventID, r.Type, r.EndpointID, r.Status, r.Attempts, r.Replay,
			r.NextAttemptAt, r.CreatedAt, []Attempt{}}
		index[r.ID], ids[i] = i, r.ID
	}
	rows, err = s.DB.Query(ctx, `SELECT delivery_id, status_code, error, duration_ms, attempted_at
		FROM webhook_attempts WHERE delivery_id = ANY($1) ORDER BY id`, ids)
	if err != nil {
		return nil, err
	}
	var id int64
	var a Attempt
	_, err = pgx.ForEachRow(rows, []any{&id, &a.StatusCode, &a.Error, &a.DurationMS, &a.AttemptedAt}, func() error {
		d := &deliveries[index[id]]
		d.History = append(d.History, a)
		return nil
	})
	return deliveries, err
}

type deliveryRow struct {
	ID            int64     `db:"id"`
	EventID       string    `db:"event_id"`
	Type          string    `db:"type"`
	EndpointID    string    `db:"endpoint_id"`
	Status        string    `db:"status"`
	Attempts      int       `db:"attempts"`
	Replay        bool      `db:"replay"`
	NextAttemptAt time.Time `db:"next_attempt_at"`
	CreatedAt     time.Time `db:"created_at"`
}
