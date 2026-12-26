package tests

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
)

func TestDashboardDoubleSubmitRefundsOnce(t *testing.T) {
	h := newHarness(t)
	p := h.pay("tok_success")
	ctx := context.Background()
	var merchantID string
	if err := h.api.DB.QueryRow(ctx, `SELECT merchant_id FROM payments WHERE id = $1`, p.ID).Scan(&merchantID); err != nil {
		t.Fatal(err)
	}
	token, err := h.api.Merchants.NewSession(ctx, merchantID)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			form := url.Values{"refunded": {"0"}, "amount": {"10.00"}}
			req, _ := http.NewRequest("POST", h.server.URL+"/dashboard/payments/"+p.ID+"/refund", strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.AddCookie(&http.Cookie{Name: "lg_session", Value: token})
			resp, err := client.Do(req)
			if err != nil {
				t.Error(err)
				return
			}
			resp.Body.Close()
		})
	}
	wg.Wait()
	if got := h.get(p.ID).RefundedAmount; got != 1000 {
		t.Fatalf("refunded %d after repeated submits of one form, want 1000", got)
	}
}

func TestNULInTextIsAClientError(t *testing.T) {
	h := newHarness(t)
	nul := "a\\u0000b"
	for name, tc := range map[string]struct{ method, path, body string }{
		"description": {"POST", "/v1/payments", `{"amount":1,"currency":"USD","description":"` + nul + `"}`},
		"name":        {"POST", "/v1/merchants", `{"name":"` + nul + `","email":"a@example.com"}`},
		"path":        {"GET", "/v1/payments/%00", ""},
		"query":       {"GET", "/v1/payments?status=%00", ""},
	} {
		if got := h.call(tc.method, tc.path, h.key, name, tc.body, nil).StatusCode; got != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", name, got)
		}
	}
}
