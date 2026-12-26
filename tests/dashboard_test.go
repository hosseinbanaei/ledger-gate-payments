package tests

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"ledgergate/internal/webhook"
)

func TestDashboardActions(t *testing.T) {
	h := newHarness(t)
	jar := map[string]string{}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	do := func(method, path string, form url.Values) (int, string, string) {
		t.Helper()
		req, _ := http.NewRequest(method, h.server.URL+path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		for name, value := range jar {
			req.AddCookie(&http.Cookie{Name: name, Value: value})
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		for _, c := range resp.Cookies() {
			jar[c.Name] = c.Value
		}
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header.Get("Location"), string(body)
	}
	expect := func(want int, method, path string, form url.Values) (string, string) {
		t.Helper()
		status, location, body := do(method, path, form)
		if status != want {
			t.Fatalf("%s %s: %d, want %d\n%s", method, path, status, want, body)
		}
		return location, body
	}

	expect(303, "GET", "/dashboard/keys", nil) // signed out
	expect(401, "POST", "/dashboard/signin", url.Values{"api_key": {"lg_test_wrong"}})
	expect(303, "POST", "/dashboard/signin", url.Values{"api_key": {h.key}})

	expect(400, "POST", "/dashboard/payments", url.Values{"amount": {"1.001"}, "currency": {"USD"}})
	expect(400, "POST", "/dashboard/payments", url.Values{"amount": {"1"}, "currency": {"USD"}, "description": {"a\x00b"}})
	payment, _ := expect(303, "POST", "/dashboard/payments", url.Values{"amount": {"12.50"}, "currency": {"USD"}})
	expect(303, "POST", payment+"/confirm", url.Values{"payment_method": {"tok_success"}})
	expect(303, "POST", payment+"/refund", url.Values{"refunded": {"0"}, "amount": {"2.50"}})
	expect(400, "POST", payment+"/refund", url.Values{"refunded": {"0"}, "amount": {"2.50"}}) // stale form
	_, page := expect(200, "GET", payment, nil)
	for _, want := range []string{"12.50 USD", "2.50 USD", "Refund of"} {
		if !strings.Contains(page, want) {
			t.Errorf("payment page lacks %q", want)
		}
	}

	_, page = expect(200, "POST", "/dashboard/webhooks", url.Values{"url": {"http://127.0.0.1:1/x"}})
	if !strings.Contains(page, "whsec_") {
		t.Error("secret not shown once")
	}
	var id string
	if err := h.api.DB.QueryRow(context.Background(), `SELECT id FROM webhook_endpoints`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	expect(200, "POST", "/dashboard/webhooks/"+id+"/rotate", nil)
	expect(303, "POST", "/dashboard/webhooks/"+id+"/disable", nil)
	expect(400, "POST", "/dashboard/webhooks/"+id+"/rotate", nil)
	var endpoints struct{ Data []webhook.Endpoint }
	h.call("GET", "/v1/webhook-endpoints", h.key, "", "", &endpoints)
	if len(endpoints.Data) != 1 || endpoints.Data[0].Enabled {
		t.Errorf("endpoint not disabled: %+v", endpoints.Data)
	}

	_, page = expect(200, "POST", "/dashboard/keys", nil)
	ids := regexp.MustCompile(`/dashboard/keys/(key_\w+)/revoke`).FindAllStringSubmatch(page, -1)
	if len(ids) != 2 {
		t.Fatalf("%d keys", len(ids))
	}
	expect(303, "POST", "/dashboard/keys/"+ids[0][1]+"/revoke", nil)
	expect(400, "POST", "/dashboard/keys/"+ids[1][1]+"/revoke", nil) // the last key stays
	expect(303, "POST", "/dashboard/reconciliation", nil)

	token := jar["lg_session"]
	expect(303, "POST", "/dashboard/signout", nil)
	jar["lg_session"] = token
	expect(303, "GET", "/dashboard/keys", nil) // the old session is gone on the server
}

func TestReadinessAndMetrics(t *testing.T) {
	h := newHarness(t)
	var ready struct{ Status, Database, Worker string }
	h.call("GET", "/readyz", "", "", "", &ready)
	if ready.Database != "up" || ready.Worker != "down" {
		t.Errorf("without a worker: %+v", ready)
	}
	h.pay("tok_success")
	rec := scrape(t, h.api.Metrics.Handler())
	for _, want := range []string{`lg_db_up 1`, `lg_payments{rail="simulator",status="succeeded"} 1`, `lg_http_requests_total`} {
		if !strings.Contains(rec, want) {
			t.Errorf("metrics lack %s", want)
		}
	}
}

func TestSimulatedChainPaymentOverTheAPI(t *testing.T) {
	h := newHarness(t)
	var p struct{ ID, Status string }
	h.call("POST", "/v1/payments", h.key, "c", `{"amount":500,"currency":"ETH","rail":"sim_chain"}`, &p)
	if got := h.call("POST", "/v1/test/payments/"+p.ID+"/chain-pay", h.key, "", "", nil).StatusCode; got != http.StatusAccepted {
		t.Fatalf("chain-pay: %d", got)
	}
	logs, err := h.api.Payments.Chains["sim_chain"].Payments(context.Background(), reference(t, h, p.ID), 0, 1<<62)
	if err != nil || len(logs) != 1 || logs[0].Amount != 500 {
		t.Fatalf("%+v %v", logs, err)
	}
}
