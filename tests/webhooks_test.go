package tests

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"ledgergate/internal/webhook"
)

func TestDeliveryRetriesSignsRotatesAndReplays(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	type received struct {
		header string
		body   []byte
	}
	var mu sync.Mutex
	var got []received
	failures := 2
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		body, _ := io.ReadAll(r.Body)
		got = append(got, received{r.Header.Get(webhook.SignatureHeader), body})
		if failures > 0 {
			failures--
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer sink.Close()

	var created struct {
		Endpoint webhook.Endpoint
		Secret   string
	}
	h.call("POST", "/v1/webhook-endpoints", h.key, "", `{"url":"`+sink.URL+`"}`, &created)
	var rotated struct{ Secret string }
	h.call("POST", "/v1/webhook-endpoints/"+created.Endpoint.ID+"/rotate-secret", h.key, "", "", &rotated)
	h.call("POST", "/v1/payments", h.key, "a", `{"amount":500,"currency":"USD"}`, nil)

	dispatcher := webhook.Dispatcher{Service: h.api.Webhooks, Client: webhook.NewClient(true),
		BaseDelay: time.Millisecond, MaxAttempts: 5}
	drain := func(want int) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(2 * time.Millisecond) {
			if _, err := dispatcher.DeliverOne(ctx); err != nil {
				t.Fatal(err)
			}
			if h.count(`SELECT count(*) FROM webhook_deliveries WHERE status = 'succeeded'`) == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("delivery did not succeed")
			}
		}
	}
	drain(1)
	if len(got) != 3 || h.count(`SELECT count(*) FROM webhook_attempts`) != 3 {
		t.Fatalf("%d requests", len(got))
	}
	for _, secret := range []string{created.Secret, rotated.Secret} {
		if err := webhook.Verify(got[2].header, got[2].body, secret, time.Now()); err != nil {
			t.Errorf("signature during rotation: %v", err)
		}
	}
	var eventID string
	if err := h.api.DB.QueryRow(ctx, `SELECT id FROM events`).Scan(&eventID); err != nil {
		t.Fatal(err)
	}
	h.call("POST", "/v1/events/"+eventID+"/replay", h.key, "", "", nil)
	drain(2)
	if string(got[3].body) != string(got[2].body) {
		t.Error("replay changed the payload")
	}
}

func TestDeliveryHistoryHidesTransportDetails(t *testing.T) {
	h := newHarness(t)
	h.call("POST", "/v1/webhook-endpoints", h.key, "", `{"url":"http://127.0.0.1:1/hook"}`, nil)
	h.pay("")
	dispatcher := webhook.Dispatcher{Service: h.api.Webhooks, Client: webhook.NewClient(false),
		BaseDelay: time.Hour, MaxAttempts: 2}
	if _, err := dispatcher.DeliverOne(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := h.count(`SELECT count(*) FROM webhook_attempts WHERE error = 'connection failed'`); n != 1 {
		t.Fatal("transport error was not replaced")
	}
}

func TestPublicClientRefusesPrivateAddresses(t *testing.T) {
	sink := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer sink.Close()
	if resp, err := webhook.NewClient(false).Get(sink.URL); err == nil {
		resp.Body.Close()
		t.Fatal("loopback was reachable")
	}
}
