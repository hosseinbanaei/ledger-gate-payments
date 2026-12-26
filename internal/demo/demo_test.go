package demo

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"ledgergate/internal/payment"
)

func call(t *testing.T, s *State, method, path string, form url.Values) (int, string) {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code == http.StatusSeeOther {
		return call(t, s, http.MethodGet, w.Header().Get("Location"), nil)
	}
	return w.Code, w.Body.String()
}

func TestEverySectionAndFlow(t *testing.T) {
	s := Load("")
	if _, body := call(t, s, "GET", "/dashboard/", nil); !strings.Contains(body, Key) || !strings.Contains(body, "simulated") {
		t.Fatal("signed-out visitor must see the demo account and the simulation notice")
	}
	if code, _ := call(t, s, "POST", "/dashboard/signin", url.Values{"api_key": {"wrong"}}); code != 401 {
		t.Fatal("wrong key accepted", code)
	}
	call(t, s, "POST", "/dashboard/signin", url.Values{"api_key": {Key}})

	for _, path := range []string{"", "payments", "payments?status=succeeded", "ledger", "webhooks", "reconciliation", "testnet", "keys", "docs", "payments/" + s.Payments[0].ID} {
		if code, body := call(t, s, "GET", "/dashboard/"+path, nil); code != 200 || !strings.HasSuffix(strings.TrimSpace(body), "</html>") {
			t.Fatal(path, code)
		}
	}
	if len(s.Runs[0].Issues) != 1 || s.Runs[0].Issues[0].Kind != "amount_mismatch" {
		t.Fatalf("seed must show exactly the short settlement: %+v", s.Runs[0].Issues)
	}

	code, _ := call(t, s, "POST", "/dashboard/payments", url.Values{"amount": {"10.00"}, "currency": {"USD"}, "rail": {payment.RailSimulator}})
	id := s.Payments[0].ID
	if code != 200 {
		t.Fatal(code)
	}
	call(t, s, "POST", "/dashboard/payments/"+id+"/confirm", url.Values{"payment_method": {"tok_success"}})
	refund := url.Values{"amount": {"4.00"}, "refunded": {"0"}}
	call(t, s, "POST", "/dashboard/payments/"+id+"/refund", refund)
	if code, _ := call(t, s, "POST", "/dashboard/payments/"+id+"/refund", refund); code != 400 {
		t.Fatal("a repeated refund form must be refused", code)
	}
	if p := s.find(id); p.Status != payment.Succeeded || p.Fee != 25 || p.RefundedAmount != 400 {
		t.Fatalf("%+v", p)
	}
	for _, e := range s.Entries {
		if err := e.Validate(); err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range []string{"keys", "reconciliation"} {
		if code, _ := call(t, s, "POST", "/dashboard/"+step, nil); code != 200 {
			t.Fatal(step, code)
		}
	}
	if code, _ := call(t, s, "POST", "/dashboard/webhooks", url.Values{"url": {"javascript:alert(1)"}}); code != 400 {
		t.Fatal("bad endpoint accepted", code)
	}

	restored := Load(s.Save())
	if !restored.SignedIn || len(restored.Payments) != len(s.Payments) || restored.Keys[0].Secret != Key {
		t.Fatal("state does not survive a reload")
	}
	if _, body := call(t, restored, "POST", "/dashboard/signout", nil); !strings.Contains(body, "Open a sandbox") {
		t.Fatal("sign out")
	}
}
