package tests

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"ledgergate/internal/ledger"
	"ledgergate/internal/payment"
	"ledgergate/internal/recon"
)

type balances struct{ Data []ledger.Balance }

func (h *harness) balance(account string) int64 {
	h.t.Helper()
	var b balances
	h.call("GET", "/v1/ledger/balances", h.key, "", "", &b)
	for _, x := range b.Data {
		if x.Account == account {
			return x.Balance
		}
	}
	return 0
}

func TestLifecyclePostsBalancedEntriesOnlyForCapturedMoney(t *testing.T) {
	h := newHarness(t)
	for method, want := range map[string]string{
		"tok_success": payment.Succeeded, "tok_decline": payment.Declined, "tok_fail": payment.Failed,
		"tok_pending": payment.Pending, "tok_expire": payment.Pending,
	} {
		if got := h.pay(method).Status; got != want {
			t.Errorf("%s: status %q, want %q", method, got, want)
		}
	}
	if n := h.count(`SELECT count(*) FROM journal_entries`); n != 1 {
		t.Fatalf("%d entries, want 1", n)
	}
	if h.balance(ledger.Clearing) != 10000 || h.balance(ledger.Payable) != 9750 || h.balance(ledger.FeeRevenue) != 250 {
		t.Error("unexpected balances")
	}

	if _, err := h.api.DB.Exec(context.Background(), `UPDATE payments SET expires_at = now() WHERE payment_method = 'tok_expire'`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.Payments.ResolveDue(context.Background(), h.api.DB); err != nil {
		t.Fatal(err)
	}
	for status, want := range map[string]int{payment.Succeeded: 2, payment.Expired: 1, payment.Pending: 0} {
		if n := h.count(`SELECT count(*) FROM payments WHERE status = $1`, status); n != want {
			t.Errorf("%s: %d, want %d", status, n, want)
		}
	}
}

func TestConcurrentRetriesCreateOnePayment(t *testing.T) {
	h := newHarness(t)
	ids := make([]string, 12)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Go(func() {
			var p payment.Payment
			h.call("POST", "/v1/payments", h.key, "order-1", `{"amount":500,"currency":"USD"}`, &p)
			ids[i] = p.ID
		})
	}
	wg.Wait()
	for _, id := range ids {
		if id == "" || id != ids[0] {
			t.Fatalf("different responses: %q", ids)
		}
	}
	if n := h.count(`SELECT count(*) FROM payments`); n != 1 {
		t.Fatalf("%d payments", n)
	}
	resp := h.call("POST", "/v1/payments", h.key, "order-1", `{"amount":501,"currency":"USD"}`, nil)
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("reused key with another body: %d", resp.StatusCode)
	}
}

func TestConcurrentRefundsNeverExceedThePayment(t *testing.T) {
	h := newHarness(t)
	p := h.pay("tok_success")
	codes := make([]int, 10)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Go(func() {
			codes[i] = h.call("POST", "/v1/payments/"+p.ID+"/refunds", h.key, "r"+string(rune('a'+i)),
				`{"amount":3000}`, nil).StatusCode
		})
	}
	wg.Wait()
	ok := 0
	for _, c := range codes {
		if c == http.StatusCreated {
			ok++
		}
	}
	if ok != 3 || h.get(p.ID).RefundedAmount != 9000 || h.balance(ledger.Clearing) != 1000 {
		t.Fatalf("accepted %d refunds, refunded %d", ok, h.get(p.ID).RefundedAmount)
	}
}

func TestDatabaseProtectsTheLedger(t *testing.T) {
	h := newHarness(t)
	h.pay("tok_success")
	ctx := context.Background()
	var merchantID string
	if err := h.api.DB.QueryRow(ctx, `SELECT merchant_id FROM journal_entries`).Scan(&merchantID); err != nil {
		t.Fatal(err)
	}
	for name, sql := range map[string]string{
		"update line":     `UPDATE journal_lines SET amount = amount + 1`,
		"delete entry":    `DELETE FROM journal_entries`,
		"truncate":        `TRUNCATE journal_lines`,
		"append to entry": `INSERT INTO journal_lines (entry_id, account_id, direction, amount) SELECT entry_id, account_id, direction, amount FROM journal_lines`,
		"empty entry":     `INSERT INTO journal_entries (merchant_id, source_ref, description) VALUES ('` + merchantID + `', 'x', 'x')`,
		"unbalanced entry": `WITH e AS (INSERT INTO journal_entries (merchant_id, source_ref, description)
			VALUES ('` + merchantID + `', 'y', 'y') RETURNING id)
			INSERT INTO journal_lines (entry_id, account_id, direction, amount)
			SELECT e.id, a.id, 'debit', 5 FROM e, ledger_accounts a LIMIT 2`,
	} {
		if _, err := h.api.DB.Exec(ctx, sql); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestReconciliationReportsProcessorDifferences(t *testing.T) {
	h := newHarness(t)
	h.pay("tok_success")
	short, missing := h.pay("tok_settle_short"), h.pay("tok_settle_missing")
	var run recon.Run
	h.call("POST", "/v1/reconciliation/runs", h.key, "", "", &run)
	got := map[string]string{}
	for _, i := range run.Issues {
		got[i.Reference] = i.Kind
	}
	if run.Checked != 3 || len(got) != 2 || got[short.ID] != "amount_mismatch" || got[missing.ID] != "missing_in_processor" {
		t.Fatalf("checked %d, issues %v", run.Checked, got)
	}
}

func TestMerchantsAreIsolatedAndKeysAreRequired(t *testing.T) {
	h := newHarness(t)
	p := h.pay("tok_success")
	other := h.register("Other")
	for name, tc := range map[string]struct {
		method, path, key string
		want              int
	}{
		"no key":        {"GET", "/v1/payments/" + p.ID, "", 401},
		"wrong key":     {"GET", "/v1/payments/" + p.ID, "lg_test_nope", 401},
		"other read":    {"GET", "/v1/payments/" + p.ID, other, 404},
		"other refund":  {"POST", "/v1/payments/" + p.ID + "/refunds", other, 404},
		"other confirm": {"POST", "/v1/payments/" + p.ID + "/confirm", other, 400},
	} {
		if got := h.call(tc.method, tc.path, tc.key, name, "", nil).StatusCode; got != tc.want {
			t.Errorf("%s: %d, want %d", name, got, tc.want)
		}
	}
	resp := h.call("POST", "/v1/payments", h.key, "bad", `{"amount":1,"currency":"USD","extra":1}`, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("unknown field: %d", resp.StatusCode)
	}
}

func TestKeyRotationRevokesOldKey(t *testing.T) {
	h := newHarness(t)
	var keys struct{ Data []struct{ ID string } }
	h.call("GET", "/v1/api-keys", h.key, "", "", &keys)
	old := keys.Data[0].ID
	if got := h.call("DELETE", "/v1/api-keys/"+old, h.key, "", "", nil).StatusCode; got != http.StatusConflict {
		t.Fatalf("revoking the only key: %d", got)
	}
	var created struct {
		APIKey string `json:"api_key"`
	}
	h.call("POST", "/v1/api-keys", h.key, "", "", &created)
	h.call("DELETE", "/v1/api-keys/"+old, created.APIKey, "", "", nil)
	if got := h.call("GET", "/v1/merchant", h.key, "", "", nil).StatusCode; got != http.StatusUnauthorized {
		t.Errorf("revoked key: %d", got)
	}
}

func TestDashboardSandboxAndCrossSiteProtection(t *testing.T) {
	h := newHarness(t)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	post := func(site string) *http.Response {
		req, _ := http.NewRequest("POST", h.server.URL+"/dashboard/sandbox", strings.NewReader(url.Values{}.Encode()))
		req.Header.Set("Sec-Fetch-Site", site)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode >= 400 && site == "same-origin" {
			t.Log(string(body))
		}
		return resp
	}
	if got := post("cross-site").StatusCode; got != http.StatusForbidden {
		t.Fatalf("cross-site POST: %d", got)
	}
	resp := post("same-origin")
	if resp.StatusCode != http.StatusSeeOther || len(resp.Cookies()) != 1 {
		t.Fatalf("sandbox: %d", resp.StatusCode)
	}
	var id string
	if err := h.api.DB.QueryRow(context.Background(), `SELECT id FROM payments WHERE description = 'Workshop ticket'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"", "payments", "payments/" + id, "ledger", "webhooks", "reconciliation", "testnet", "keys", "docs"} {
		req, _ := http.NewRequest("GET", h.server.URL+"/dashboard/"+path, nil)
		req.AddCookie(resp.Cookies()[0])
		page, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		page.Body.Close()
		if page.StatusCode != http.StatusOK {
			t.Errorf("/dashboard/%s: %d", path, page.StatusCode)
		}
	}
}
