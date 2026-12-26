package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"ledgergate/internal/chain"
	"ledgergate/internal/dashboard"
	"ledgergate/internal/httpapi"
	"ledgergate/internal/merchant"
	"ledgergate/internal/obs"
	"ledgergate/internal/payment"
	"ledgergate/internal/store"
	"ledgergate/internal/testdb"
	"ledgergate/internal/webhook"
)

type harness struct {
	t      *testing.T
	api    *httpapi.Server
	server *httptest.Server
	key    string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	db := testdb.New(t)
	aead, err := webhook.NewCipher(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	api := &httpapi.Server{
		DB:        db,
		Merchants: merchant.Service{DB: db},
		Webhooks:  webhook.Service{DB: db, Cipher: aead, AllowPrivate: true},
		Payments: payment.Service{FeeBPS: 250, PendingDelay: time.Millisecond, Confirmations: 3,
			Chains: map[string]chain.Client{chain.RailSim: chain.Sim{DB: db, BlockTime: time.Second}}},
		Metrics:   obs.NewMetrics(db),
		RateLimit: 10000,
	}
	dash := dashboard.Dashboard{API: api}
	h := &harness{t: t, api: api}
	h.server = httptest.NewServer(api.Handler(dash.Handler()))
	t.Cleanup(h.server.Close)
	h.key = h.register("Acme")
	return h
}

func (h *harness) register(name string) string {
	h.t.Helper()
	_, key, err := h.api.Merchants.Register(context.Background(), name, "dev@example.com", false)
	if err != nil {
		h.t.Fatal(err)
	}
	return key
}

// call sends a request and decodes the JSON response into out when given.
func (h *harness) call(method, path, key, idempotencyKey, body string, out any) *http.Response {
	h.t.Helper()
	req, err := http.NewRequest(method, h.server.URL+path, bytes.NewBufferString(body))
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	if idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", idempotencyKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Error(err)
		return &http.Response{}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		h.t.Error(err)
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			h.t.Errorf("%s %s: %d %s", method, path, resp.StatusCode, data)
		}
	}
	return resp
}

func (h *harness) pay(method string) payment.Payment {
	h.t.Helper()
	var p payment.Payment
	h.call("POST", "/v1/payments", h.key, store.NewID("k"), `{"amount":10000,"currency":"USD"}`, &p)
	if method != "" {
		h.call("POST", "/v1/payments/"+p.ID+"/confirm", h.key, store.NewID("k"),
			`{"payment_method":"`+method+`"}`, &p)
	}
	return p
}

func (h *harness) get(id string) (p payment.Payment) {
	h.t.Helper()
	h.call("GET", "/v1/payments/"+id, h.key, "", "", &p)
	return p
}

func (h *harness) count(query string, args ...any) (n int) {
	h.t.Helper()
	if err := h.api.DB.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func scrape(t *testing.T, handler http.Handler) string {
	t.Helper()
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	return rec.Body.String()
}

func reference(t *testing.T, h *harness, paymentID string) (ref [32]byte) {
	t.Helper()
	var raw []byte
	if err := h.api.DB.QueryRow(context.Background(), `SELECT reference FROM crypto_payments WHERE payment_id = $1`,
		paymentID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	return [32]byte(raw)
}
