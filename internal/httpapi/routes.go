package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"ledgergate/internal/chain"
	"ledgergate/internal/ledger"
	"ledgergate/internal/payment"
	"ledgergate/internal/recon"
	"ledgergate/internal/store"

	"github.com/jackc/pgx/v5"
)

type caller struct {
	merchantID, keyID string
	body              []byte
}

// handler returns a status and a JSON value, or an error.
type handler func(r *http.Request, c caller) (int, any, error)

func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) (caller, bool) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	var c caller
	var err error
	if ok {
		c.merchantID, c.keyID, err = s.Merchants.Authenticate(r.Context(), token)
	}
	if !ok || err != nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "a valid API key is required")
		return c, false
	}
	if !s.byMerchant.allow(c.merchantID) {
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusTooManyRequests, "rate_limited", "too many requests")
		return c, false
	}
	if c.body, err = io.ReadAll(r.Body); err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "invalid_request", "body too large")
		return c, false
	}
	return c, true
}

func (s *Server) auth(h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, ok := s.authenticate(w, r)
		if !ok {
			return
		}
		status, v, err := h(r, c)
		if err != nil {
			fail(w, r, err)
			return
		}
		writeJSON(w, status, v)
	}
}

// idempotent runs a money-moving operation at most once per Idempotency-Key. The key, the
// operation and the stored response share one transaction; concurrent retries wait on the
// key's unique index and then receive the first response.
func (s *Server) idempotent(status int, op func(r *http.Request, c caller, tx pgx.Tx) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, ok := s.authenticate(w, r)
		if !ok {
			return
		}
		key := r.Header.Get("Idempotency-Key")
		if key == "" || len(key) > 200 {
			writeError(w, http.StatusBadRequest, "invalid_request", "an Idempotency-Key header (1-200 characters) is required")
			return
		}
		hash := sha256.Sum256(append([]byte(r.Method+" "+r.URL.Path+"\n"), c.body...))
		var response []byte
		var replayed, conflict bool
		code := status
		// shortcut: keys are kept forever; expire them when the table needs pruning.
		err := store.Tx(r.Context(), s.DB, func(tx pgx.Tx) error {
			tag, err := tx.Exec(r.Context(), `INSERT INTO idempotency_keys (merchant_id, key, request_hash)
				VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, c.merchantID, key, hash[:])
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				var stored []byte
				if err := tx.QueryRow(r.Context(), `SELECT request_hash, status, response FROM idempotency_keys
					WHERE merchant_id = $1 AND key = $2`, c.merchantID, key).Scan(&stored, &code, &response); err != nil {
					return err
				}
				replayed, conflict = true, !bytes.Equal(stored, hash[:])
				return nil
			}
			v, err := op(r, c, tx)
			if err != nil {
				return err
			}
			if response, err = json.Marshal(v); err != nil {
				return err
			}
			_, err = tx.Exec(r.Context(), `UPDATE idempotency_keys SET status = $3, response = $4
				WHERE merchant_id = $1 AND key = $2`, c.merchantID, key, code, response)
			return err
		})
		switch {
		case err != nil:
			fail(w, r, err)
		case conflict:
			writeError(w, http.StatusUnprocessableEntity, "idempotency_key_reused",
				"this Idempotency-Key was used for a different request")
		default:
			if replayed {
				w.Header().Set("Idempotent-Replayed", "true")
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			_, _ = w.Write(response)
		}
	}
}

func list[T any](items []T, err error) (int, any, error) {
	if items == nil {
		items = []T{}
	}
	return http.StatusOK, map[string]any{"data": items}, err
}

func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	if !s.AllowSignup(r) {
		writeError(w, http.StatusTooManyRequests, "rate_limited", "too many registrations")
		return
	}
	var in struct{ Name, Email string }
	body, err := io.ReadAll(r.Body)
	if err == nil {
		err = decode(body, &in)
	}
	if err != nil {
		fail(w, r, errBody)
		return
	}
	m, key, err := s.Merchants.Register(r.Context(), in.Name, in.Email, false)
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"merchant": m, "api_key": key})
}

func (s *Server) routes(mux *http.ServeMux) {
	mux.Handle("GET /v1/merchant", s.auth(func(r *http.Request, c caller) (int, any, error) {
		m, err := s.Merchants.Get(r.Context(), c.merchantID)
		return http.StatusOK, m, err
	}))

	mux.Handle("GET /v1/api-keys", s.auth(func(r *http.Request, c caller) (int, any, error) {
		return list(s.Merchants.Keys(r.Context(), c.merchantID))
	}))
	mux.Handle("POST /v1/api-keys", s.auth(func(r *http.Request, c caller) (int, any, error) {
		k, secret, err := s.Merchants.CreateKey(r.Context(), c.merchantID, c.keyID)
		return http.StatusCreated, map[string]any{"key": k, "api_key": secret}, err
	}))
	mux.Handle("DELETE /v1/api-keys/{id}", s.auth(func(r *http.Request, c caller) (int, any, error) {
		grace, err := seconds(r.URL.Query().Get("grace_seconds"), 0)
		if err != nil {
			return 0, nil, err
		}
		err = s.Merchants.ExpireKey(r.Context(), c.merchantID, c.keyID, r.PathValue("id"), grace)
		return http.StatusOK, map[string]bool{"revoked": true}, err
	}))

	mux.Handle("POST /v1/payments", s.idempotent(http.StatusCreated, func(r *http.Request, c caller, tx pgx.Tx) (any, error) {
		var in payment.CreateParams
		if err := decode(c.body, &in); err != nil {
			return nil, err
		}
		return s.Payments.Create(r.Context(), tx, c.merchantID, in)
	}))
	mux.Handle("POST /v1/payments/{id}/confirm", s.idempotent(http.StatusOK, func(r *http.Request, c caller, tx pgx.Tx) (any, error) {
		var in struct {
			PaymentMethod string `json:"payment_method"`
		}
		if err := decode(c.body, &in); err != nil {
			return nil, err
		}
		return s.Payments.Confirm(r.Context(), tx, c.merchantID, r.PathValue("id"), in.PaymentMethod)
	}))
	mux.Handle("POST /v1/payments/{id}/refunds", s.idempotent(http.StatusCreated, func(r *http.Request, c caller, tx pgx.Tx) (any, error) {
		var in struct {
			Amount int64  `json:"amount"`
			Reason string `json:"reason"`
		}
		if err := decode(c.body, &in); err != nil {
			return nil, err
		}
		return s.Payments.Refund(r.Context(), tx, c.merchantID, c.keyID, r.PathValue("id"), in.Amount, in.Reason)
	}))
	mux.Handle("GET /v1/payments", s.auth(func(r *http.Request, c caller) (int, any, error) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		return list(s.Payments.List(r.Context(), s.DB, c.merchantID, r.URL.Query().Get("status"), limit))
	}))
	mux.Handle("GET /v1/payments/{id}", s.auth(func(r *http.Request, c caller) (int, any, error) {
		p, err := s.Payments.Get(r.Context(), s.DB, c.merchantID, r.PathValue("id"))
		return http.StatusOK, p, err
	}))
	mux.Handle("GET /v1/payments/{id}/refunds", s.auth(func(r *http.Request, c caller) (int, any, error) {
		return list(s.Payments.Refunds(r.Context(), s.DB, c.merchantID, r.PathValue("id")))
	}))
	mux.Handle("POST /v1/test/payments/{id}/chain-pay", s.auth(func(r *http.Request, c caller) (int, any, error) {
		var in struct {
			Amount int64 `json:"amount"`
		}
		if err := decode(c.body, &in); err != nil {
			return 0, nil, err
		}
		hash, err := s.PayTestChain(r.Context(), c.merchantID, r.PathValue("id"), in.Amount)
		return http.StatusAccepted, map[string]string{"transaction_hash": hash}, err
	}))

	mux.Handle("GET /v1/ledger/entries", s.auth(func(r *http.Request, c caller) (int, any, error) {
		q := r.URL.Query()
		before, _ := strconv.ParseInt(q.Get("before"), 10, 64)
		limit, _ := strconv.Atoi(q.Get("limit"))
		return list(ledger.Entries(r.Context(), s.DB, c.merchantID,
			ledger.Filter{SourceRef: q.Get("source_ref"), BeforeID: before, Limit: limit}))
	}))
	mux.Handle("GET /v1/ledger/balances", s.auth(func(r *http.Request, c caller) (int, any, error) {
		return list(ledger.Balances(r.Context(), s.DB, c.merchantID))
	}))

	mux.Handle("GET /v1/webhook-endpoints", s.auth(func(r *http.Request, c caller) (int, any, error) {
		return list(s.Webhooks.Endpoints(r.Context(), c.merchantID))
	}))
	mux.Handle("POST /v1/webhook-endpoints", s.auth(func(r *http.Request, c caller) (int, any, error) {
		var in struct {
			URL string `json:"url"`
		}
		if err := decode(c.body, &in); err != nil {
			return 0, nil, err
		}
		e, secret, err := s.Webhooks.Create(r.Context(), c.merchantID, c.keyID, in.URL, "")
		return http.StatusCreated, map[string]any{"endpoint": e, "secret": secret}, err
	}))
	mux.Handle("DELETE /v1/webhook-endpoints/{id}", s.auth(func(r *http.Request, c caller) (int, any, error) {
		err := s.Webhooks.Disable(r.Context(), c.merchantID, c.keyID, r.PathValue("id"))
		return http.StatusOK, map[string]bool{"disabled": true}, err
	}))
	mux.Handle("POST /v1/webhook-endpoints/{id}/rotate-secret", s.auth(func(r *http.Request, c caller) (int, any, error) {
		overlap, err := seconds(r.URL.Query().Get("overlap_seconds"), 24*time.Hour)
		if err != nil {
			return 0, nil, err
		}
		secret, err := s.Webhooks.Rotate(r.Context(), c.merchantID, c.keyID, r.PathValue("id"), overlap)
		return http.StatusOK, map[string]string{"secret": secret}, err
	}))
	mux.Handle("GET /v1/webhook-deliveries", s.auth(func(r *http.Request, c caller) (int, any, error) {
		return list(s.Webhooks.Deliveries(r.Context(), c.merchantID))
	}))
	mux.Handle("GET /v1/events", s.auth(func(r *http.Request, c caller) (int, any, error) {
		return list(s.Webhooks.Events(r.Context(), c.merchantID))
	}))
	mux.Handle("POST /v1/events/{id}/replay", s.auth(func(r *http.Request, c caller) (int, any, error) {
		n, err := s.Webhooks.Replay(r.Context(), c.merchantID, c.keyID, r.PathValue("id"))
		return http.StatusAccepted, map[string]int64{"queued": n}, err
	}))

	mux.Handle("GET /v1/reconciliation/runs", s.auth(func(r *http.Request, c caller) (int, any, error) {
		return list(recon.Runs(r.Context(), s.DB, c.merchantID))
	}))
	mux.Handle("POST /v1/reconciliation/runs", s.auth(func(r *http.Request, c caller) (int, any, error) {
		run, err := recon.Execute(r.Context(), s.DB, c.merchantID)
		return http.StatusCreated, run, err
	}))
}

const maxGrace = 7 * 24 * time.Hour

func seconds(raw string, fallback time.Duration) (time.Duration, error) {
	if raw == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 || n > int(maxGrace/time.Second) {
		return 0, &payment.Error{Code: "invalid_request", Message: "seconds must be between 0 and 604800"}
	}
	return time.Duration(n) * time.Second, nil
}

// PayTestChain plays the payer on the simulated and local chains. It is refused on any
// public network, where only the payer's own wallet can send funds.
func (s *Server) PayTestChain(ctx context.Context, merchantID, paymentID string, amount int64) (string, error) {
	p, err := s.Payments.Get(ctx, s.DB, merchantID, paymentID)
	if err != nil {
		return "", err
	}
	if p.Crypto == nil || (p.Status != payment.RequiresConfirmation && p.Status != payment.Pending) {
		return "", &payment.Error{Code: "invalid_state", Message: "only an open chain payment can be paid"}
	}
	if amount == 0 {
		amount = p.Amount - p.Crypto.Received
	}
	if amount <= 0 || amount > 100*1_000_000_000 {
		return "", &payment.Error{Code: "invalid_request", Message: "amount must be between 1 gwei and 100 ETH"}
	}
	var reference [32]byte
	if _, err := hex.Decode(reference[:], []byte(strings.TrimPrefix(p.Crypto.Reference, "0x"))); err != nil {
		return "", err
	}
	switch client := s.Payments.Chains[p.Rail].(type) {
	case chain.Sim:
		return client.Pay(ctx, reference, amount)
	case *chain.EVM:
		if p.Rail == chain.RailAnvil {
			return client.PayLocal(ctx, reference, amount)
		}
	}
	return "", &payment.Error{Code: "unsupported", Message: "send this payment from your own testnet wallet"}
}
