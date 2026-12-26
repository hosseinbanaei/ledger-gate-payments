// Package merchant manages merchant accounts, API keys and dashboard sessions.
package merchant

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"net/mail"
	"strings"
	"time"

	"ledgergate/internal/store"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	keyPrefix  = "lg_test_"
	maxKeys    = 10
	sessionTTL = 12 * time.Hour
)

var (
	ErrUnauthorized = errors.New("invalid or expired credentials")
	ErrInvalid      = errors.New("name (1-100 characters) and a valid email are required")
	ErrKeyLimit     = errors.New("active API key limit reached")
	ErrNotFound     = errors.New("not found")
	ErrLastKey      = errors.New("the last permanent API key cannot be revoked")
)

type Merchant struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Email     string    `json:"email"`
	Sandbox   bool      `json:"sandbox"`
	CreatedAt time.Time `json:"created_at"`
}

type Key struct {
	ID         string     `json:"id"`
	Prefix     string     `json:"prefix"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
}

type Service struct{ DB *pgxpool.Pool }

// Register creates a merchant and its first API key. The key is returned only here.
func (s Service) Register(ctx context.Context, name, email string, sandbox bool) (m Merchant, secret string, err error) {
	name, email = strings.TrimSpace(name), strings.TrimSpace(email)
	addr, mailErr := mail.ParseAddress(email)
	if name == "" || len(name) > 100 || len(email) > 254 || mailErr != nil || addr.Address != email {
		return m, "", ErrInvalid
	}
	m = Merchant{ID: store.NewID("mer"), Name: name, Email: email, Sandbox: sandbox}
	err = store.Tx(ctx, s.DB, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO merchants (id, name, email, sandbox) VALUES ($1, $2, $3, $4)
			RETURNING created_at`, m.ID, m.Name, m.Email, m.Sandbox).Scan(&m.CreatedAt); err != nil {
			return err
		}
		var k Key
		k, secret, err = insertKey(ctx, tx, m.ID)
		if err != nil {
			return err
		}
		return store.Audit(ctx, tx, m.ID, k.ID, "merchant.registered", m.ID)
	})
	return m, secret, err
}

func insertKey(ctx context.Context, q store.Querier, merchantID string) (Key, string, error) {
	secret := keyPrefix + rand.Text() + rand.Text()
	k := Key{ID: store.NewID("key"), Prefix: secret[:len(keyPrefix)+6]}
	hash := sha256.Sum256([]byte(secret))
	err := q.QueryRow(ctx, `INSERT INTO api_keys (id, merchant_id, prefix, hash) VALUES ($1, $2, $3, $4)
		RETURNING created_at`, k.ID, merchantID, k.Prefix, hash[:]).Scan(&k.CreatedAt)
	return k, secret, err
}

// Authenticate resolves an API key. Keys carry 256 bits of randomness, so a fast hash is sufficient.
func (s Service) Authenticate(ctx context.Context, secret string) (merchantID, keyID string, err error) {
	if !strings.HasPrefix(secret, keyPrefix) {
		return "", "", ErrUnauthorized
	}
	hash := sha256.Sum256([]byte(secret))
	err = s.DB.QueryRow(ctx, `UPDATE api_keys SET last_used_at = now()
		WHERE hash = $1 AND (expires_at IS NULL OR expires_at > now()) RETURNING merchant_id, id`, hash[:]).
		Scan(&merchantID, &keyID)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrUnauthorized
	}
	return merchantID, keyID, err
}

func (s Service) Get(ctx context.Context, id string) (m Merchant, err error) {
	err = s.DB.QueryRow(ctx, `SELECT id, name, email, sandbox, created_at FROM merchants WHERE id = $1`, id).
		Scan(&m.ID, &m.Name, &m.Email, &m.Sandbox, &m.CreatedAt)
	return m, err
}

func (s Service) Keys(ctx context.Context, merchantID string) ([]Key, error) {
	rows, err := s.DB.Query(ctx, `SELECT id, prefix, created_at, last_used_at, expires_at FROM api_keys
		WHERE merchant_id = $1 AND (expires_at IS NULL OR expires_at > now()) ORDER BY created_at DESC`, merchantID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Key])
}

func (s Service) CreateKey(ctx context.Context, merchantID, actor string) (k Key, secret string, err error) {
	err = s.locked(ctx, merchantID, func(tx pgx.Tx) error {
		var active int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM api_keys
			WHERE merchant_id = $1 AND (expires_at IS NULL OR expires_at > now())`, merchantID).Scan(&active); err != nil {
			return err
		}
		if active >= maxKeys {
			return ErrKeyLimit
		}
		if k, secret, err = insertKey(ctx, tx, merchantID); err != nil {
			return err
		}
		return store.Audit(ctx, tx, merchantID, actor, "api_key.created", k.ID)
	})
	return k, secret, err
}

// ExpireKey revokes a key now (grace 0) or keeps it valid for a rotation window.
func (s Service) ExpireKey(ctx context.Context, merchantID, actor, keyID string, grace time.Duration) error {
	return s.locked(ctx, merchantID, func(tx pgx.Tx) error {
		var others int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM api_keys
			WHERE merchant_id = $1 AND id <> $2 AND expires_at IS NULL`, merchantID, keyID).Scan(&others); err != nil {
			return err
		}
		if others == 0 {
			return ErrLastKey
		}
		tag, err := tx.Exec(ctx, `UPDATE api_keys SET expires_at = least(expires_at, now() + $3::interval)
			WHERE id = $1 AND merchant_id = $2`, keyID, merchantID, grace)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return store.Audit(ctx, tx, merchantID, actor, "api_key.expired", keyID)
	})
}

// locked serialises changes to one merchant's keys.
func (s Service) locked(ctx context.Context, merchantID string, fn func(pgx.Tx) error) error {
	return store.Tx(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM merchants WHERE id = $1 FOR UPDATE`, merchantID); err != nil {
			return err
		}
		return fn(tx)
	})
}

// NewSession starts a dashboard session and returns the cookie value.
func (s Service) NewSession(ctx context.Context, merchantID string) (string, error) {
	token := rand.Text() + rand.Text()
	hash := sha256.Sum256([]byte(token))
	_, err := s.DB.Exec(ctx, `INSERT INTO sessions (hash, merchant_id, expires_at)
		VALUES ($1, $2, now() + $3::interval)`, hash[:], merchantID, sessionTTL)
	return token, err
}

func (s Service) Session(ctx context.Context, token string) (merchantID string, err error) {
	hash := sha256.Sum256([]byte(token))
	err = s.DB.QueryRow(ctx, `SELECT merchant_id FROM sessions WHERE hash = $1 AND expires_at > now()`, hash[:]).
		Scan(&merchantID)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrUnauthorized
	}
	return merchantID, err
}

func (s Service) EndSession(ctx context.Context, token string) error {
	hash := sha256.Sum256([]byte(token))
	_, err := s.DB.Exec(ctx, `DELETE FROM sessions WHERE hash = $1`, hash[:])
	return err
}
