// Package demo is an in-memory stand-in for the service, so that the dashboard can run
// entirely in a visitor's browser. It serves the real templates with simulated data.
package demo

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"ledgergate/internal/chain"
	"ledgergate/internal/dashboard/ui"
	"ledgergate/internal/ledger"
	"ledgergate/internal/merchant"
	"ledgergate/internal/money"
	"ledgergate/internal/payment"
	"ledgergate/internal/recon"
	"ledgergate/internal/webhook"
)

// Key is the public demo account. It opens nothing outside the visitor's own tab.
const Key = "lg_test_public_demo"

const (
	merchantName = "Northwind Sandbox"
	feeBPS       = 250
	pendingDelay = 5 * time.Second
	contract     = "0x000000000000000000000000000000000000dEaD"
	// shortcut: the oldest payments are dropped beyond this, so the tab's storage quota is never reached.
	keep = 100
)

type key struct {
	merchant.Key
	Secret string
}

// State is everything one visitor owns; it is stored as JSON in the visitor's tab.
type State struct {
	SignedIn   bool
	Seeded     bool
	Seq        int64
	Payments   []payment.Payment // newest first
	Refunds    []payment.Refund
	Entries    []ledger.Entry // newest first
	Processor  map[string]record
	Endpoints  []webhook.Endpoint
	Events     []webhook.Event
	Deliveries []webhook.Delivery
	Runs       []recon.Run
	Keys       []key
}

type record struct {
	Amount   int64
	Currency string
}

func (s *State) id(prefix string) string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return prefix + "_" + hex.EncodeToString(b)
}

func (s *State) next() int64 { s.Seq++; return s.Seq }

// Load restores a visitor's state, or creates a seeded one.
func Load(raw string) *State {
	s := &State{}
	if json.Unmarshal([]byte(raw), s) != nil || !s.Seeded {
		s = &State{}
		s.seed()
	}
	return s
}

func (s *State) Save() string {
	raw, _ := json.Marshal(s)
	return string(raw)
}

func (s *State) seed() {
	s.Seeded, s.Processor = true, map[string]record{}
	s.newKey(Key)
	s.addEndpoint("https://example.com/webhooks/ledgergate")
	for _, x := range []struct {
		amount                        int64
		currency, description, method string
		refund                        int64
	}{
		{4900, "USD", "Pro plan, monthly", "tok_success", 0},
		{12500, "EUR", "Workshop ticket", "tok_success", 4000},
		{1999, "USD", "Starter plan", "tok_decline", 0},
		{880, "GBP", "Add-on seats", "tok_fail", 0},
		{25000, "USD", "Annual invoice", "tok_pending", 0},
		{7500, "USD", "Short settlement example", "tok_settle_short", 0},
		{3000, "JPY", "Sticker pack", "tok_success", 0},
	} {
		p, _ := s.create(x.amount, x.currency, payment.RailSimulator, x.description)
		_ = s.confirm(p, x.method)
		if x.refund > 0 {
			_ = s.refund(p, x.refund, "Partial refund example")
		}
	}
	p, _ := s.create(25_000_000, "ETH", chain.RailSim, "Simulated chain checkout")
	_ = s.chainPay(p)
	s.reconcile()
}

func invalid(message string) error { return &payment.Error{Code: "invalid_request", Message: message} }

func (s *State) create(amount int64, currency, rail, description string) (*payment.Payment, error) {
	switch {
	case amount <= 0 || amount > money.Max:
		return nil, invalid(fmt.Sprintf("amount must be between 1 and %d minor units", money.Max))
	case !money.Supported(currency):
		return nil, invalid("unsupported currency")
	case len(description) > 500:
		return nil, invalid("description is limited to 500 characters")
	case (rail == payment.RailSimulator) == (currency == "ETH"):
		return nil, invalid("ETH requires a chain rail, and chain rails accept only ETH")
	case rail != payment.RailSimulator && rail != chain.RailSim:
		return nil, invalid(fmt.Sprintf("rail %q is not configured", rail))
	}
	now := time.Now()
	p := payment.Payment{ID: s.id("pay"), Amount: amount, Currency: currency, Rail: rail, Environment: "simulated",
		Status: payment.RequiresConfirmation, Description: description, CreatedAt: now, ExpiresAt: now.Add(30 * time.Minute)}
	if rail == chain.RailSim {
		p.Crypto = &payment.Crypto{Contract: contract, Reference: "0x" + s.id("ref")[4:], Required: 3}
	}
	s.Payments = slices.Insert(s.Payments, 0, p)
	if len(s.Payments) > keep {
		s.Payments = s.Payments[:keep]
	}
	s.emit("payment.created", p)
	return &s.Payments[0], nil
}

func open(p *payment.Payment) bool {
	return p.Status == payment.RequiresConfirmation || p.Status == payment.Pending
}

func (s *State) finish(p *payment.Payment, status, reason string) {
	p.Status, p.FailureReason = status, reason
	s.emit("payment."+status, *p)
}

func (s *State) confirm(p *payment.Payment, method string) error {
	if !slices.Contains(payment.Methods, method) {
		return invalid("unknown payment method")
	}
	if p.Rail != payment.RailSimulator || p.Status != payment.RequiresConfirmation || !time.Now().Before(p.ExpiresAt) {
		return invalid("the payment is not in a state that allows this")
	}
	p.PaymentMethod = method
	switch method {
	case "tok_decline":
		s.finish(p, payment.Declined, "card_declined")
	case "tok_fail":
		s.finish(p, payment.Failed, "processor_error")
	case "tok_pending", "tok_expire":
		s.finish(p, payment.Pending, "")
	case "tok_settle_short":
		return s.succeed(p, p.Amount-1)
	case "tok_settle_missing":
		return s.succeed(p, 0)
	default:
		return s.succeed(p, p.Amount)
	}
	return nil
}

func (s *State) succeed(p *payment.Payment, processor int64) error {
	p.Fee = money.Fee(p.Amount, feeBPS)
	lines := []ledger.Line{ledger.Debit(ledger.Clearing, p.Amount), ledger.Credit(ledger.Payable, p.Amount-p.Fee)}
	if p.Fee > 0 {
		lines = append(lines, ledger.Credit(ledger.FeeRevenue, p.Fee))
	}
	if err := s.post("payment:"+p.ID, "Payment captured", p, lines); err != nil {
		return err
	}
	if processor > 0 {
		s.Processor[p.ID] = record{processor, p.Currency}
	}
	s.finish(p, payment.Succeeded, "")
	return nil
}

func (s *State) chainPay(p *payment.Payment) error {
	if p.Crypto == nil || !open(p) {
		return invalid("the payment is not in a state that allows this")
	}
	p.Crypto.Received, p.Crypto.Confirmations, p.Crypto.TxHash = p.Amount, p.Crypto.Required, "0x"+s.id("tx")[3:]
	return s.succeed(p, p.Amount)
}

func (s *State) refund(p *payment.Payment, amount int64, reason string) error {
	if p.Status != payment.Succeeded || p.Rail != payment.RailSimulator {
		return invalid("the payment is not in a state that allows this")
	}
	remaining := p.Amount - p.RefundedAmount
	if amount == 0 {
		amount = remaining
	}
	if amount <= 0 || amount > remaining {
		return invalid(fmt.Sprintf("amount exceeds the refundable remainder of %d", remaining))
	}
	if len(reason) > 500 {
		return invalid("reason is limited to 500 characters")
	}
	r := payment.Refund{ID: s.id("ref"), PaymentID: p.ID, Amount: amount, Reason: reason, Status: payment.Succeeded, CreatedAt: time.Now()}
	if err := s.post("refund:"+r.ID, "Refund of "+p.ID, p,
		[]ledger.Line{ledger.Debit(ledger.Payable, amount), ledger.Credit(ledger.Clearing, amount)}); err != nil {
		return err
	}
	p.RefundedAmount += amount
	s.Refunds = append(s.Refunds, r)
	s.Processor[r.ID] = record{-amount, p.Currency}
	s.emit("refund.succeeded", r)
	return nil
}

func (s *State) post(ref, description string, p *payment.Payment, lines []ledger.Line) error {
	e := ledger.Entry{ID: s.next(), SourceRef: ref, Description: description, Currency: p.Currency, Rail: p.Rail,
		PostedAt: time.Now(), Lines: lines}
	if err := e.Validate(); err != nil {
		return err
	}
	// Not trimmed: balances are summed from the journal, and payments are already capped.
	s.Entries = slices.Insert(s.Entries, 0, e)
	return nil
}

// balances derives every balance from the journal lines, as the database query does.
func (s *State) balances() []ledger.Balance {
	sums := map[[3]string]*ledger.Balance{}
	for _, e := range s.Entries {
		for _, l := range e.Lines {
			k := [3]string{e.Currency, e.Rail, l.Account}
			b := sums[k]
			if b == nil {
				kind := map[string]string{ledger.Clearing: "asset", ledger.FeeRevenue: "revenue"}[l.Account]
				if kind == "" {
					kind = "liability"
				}
				b = &ledger.Balance{Account: l.Account, Type: kind, Currency: e.Currency, Rail: e.Rail}
				sums[k] = b
			}
			b.Debits += l.Debit
			b.Credits += l.Credit
		}
	}
	out := []ledger.Balance{}
	for _, b := range sums {
		b.Balance = b.Credits - b.Debits
		if b.Type == "asset" {
			b.Balance = -b.Balance
		}
		out = append(out, *b)
	}
	slices.SortFunc(out, func(a, b ledger.Balance) int {
		return strings.Compare(a.Currency+a.Rail+a.Account, b.Currency+b.Rail+b.Account)
	})
	return out
}

// reconcile compares the clearing account with the processor's figure for each reference.
func (s *State) reconcile() {
	books := map[string]record{}
	for _, e := range s.Entries {
		ref := e.SourceRef[strings.LastIndex(e.SourceRef, ":")+1:]
		for _, l := range e.Lines {
			if l.Account == ledger.Clearing {
				books[ref] = record{books[ref].Amount + l.Debit - l.Credit, e.Currency}
			}
		}
	}
	run := recon.Run{ID: s.next(), Issues: []recon.Issue{}, CreatedAt: time.Now(), Checked: len(books)}
	for ref, b := range books {
		x := s.Processor[ref]
		switch {
		case b.Amount == x.Amount:
		case x.Amount == 0:
			run.Issues = append(run.Issues, recon.Issue{Kind: "missing_in_processor", Reference: ref, Currency: b.Currency, Ledger: b.Amount})
		default:
			run.Issues = append(run.Issues, recon.Issue{Kind: "amount_mismatch", Reference: ref, Currency: b.Currency, Ledger: b.Amount, External: x.Amount})
		}
	}
	slices.SortFunc(run.Issues, func(a, b recon.Issue) int { return strings.Compare(a.Reference, b.Reference) })
	s.Runs = slices.Insert(s.Runs, 0, run)
	s.Runs = s.Runs[:min(len(s.Runs), 20)]
}

func (s *State) emit(kind string, data any) {
	raw, _ := json.Marshal(data)
	event := webhook.Event{ID: s.id("evt"), Type: kind, CreatedAt: time.Now(), Data: raw}
	s.Events = slices.Insert(s.Events, 0, event)
	s.Events = s.Events[:min(len(s.Events), 30)]
	s.deliver(event, false)
}

// deliver records a successful delivery to every enabled endpoint. Nothing leaves the browser.
func (s *State) deliver(e webhook.Event, replay bool) {
	for _, endpoint := range s.Endpoints {
		if !endpoint.Enabled {
			continue
		}
		d := webhook.Delivery{ID: s.next(), EventID: e.ID, EventType: e.Type, EndpointID: endpoint.ID,
			Status: payment.Succeeded, Attempts: 1, Replay: replay, CreatedAt: time.Now(),
			History: []webhook.Attempt{{AttemptedAt: time.Now(), StatusCode: 200, DurationMS: 40}}}
		s.Deliveries = slices.Insert(s.Deliveries, 0, d)
	}
	s.Deliveries = s.Deliveries[:min(len(s.Deliveries), 30)]
}

func (s *State) addEndpoint(address string) {
	s.Endpoints = append(s.Endpoints, webhook.Endpoint{ID: s.id("we"), URL: address, Enabled: true, CreatedAt: time.Now()})
}

func (s *State) newKey(secret string) {
	s.Keys = append(s.Keys, key{Secret: secret, Key: merchant.Key{ID: s.id("key"), Prefix: secret[:12], CreatedAt: time.Now()}})
}

// advance settles pending payments and expires old ones, the work of the real worker.
func (s *State) advance() {
	now := time.Now()
	for i := range s.Payments {
		p := &s.Payments[i]
		switch {
		case p.Status == payment.Pending && p.PaymentMethod == "tok_pending" && now.Sub(p.CreatedAt) >= pendingDelay:
			_ = s.succeed(p, p.Amount)
		case open(p) && !now.Before(p.ExpiresAt):
			s.finish(p, payment.Expired, "")
		}
	}
}

func (s *State) find(id string) *payment.Payment {
	for i := range s.Payments {
		if s.Payments[i].ID == id {
			return &s.Payments[i]
		}
	}
	return nil
}

func (s *State) filtered(keepIf func(payment.Payment) bool, limit int) []payment.Payment {
	out := []payment.Payment{}
	for _, p := range s.Payments {
		if keepIf(p) && len(out) < limit {
			out = append(out, p)
		}
	}
	return out
}

func all(payment.Payment) bool { return true }

// page renders one dashboard view; a redirect target or an error replaces the view.
type page func(w http.ResponseWriter, r *http.Request) (title, name string, data any, redirect string, err error)

// Handler serves the dashboard routes from the visitor's state.
func (s *State) Handler() http.Handler {
	mux := http.NewServeMux()
	signedOut := ui.View{Title: "Developer sandbox", DemoKey: Key}
	to := func(w http.ResponseWriter, r *http.Request, path string) {
		http.Redirect(w, r, "/dashboard/"+path, http.StatusSeeOther)
	}
	mux.HandleFunc("GET /dashboard/login", func(w http.ResponseWriter, _ *http.Request) {
		ui.Render(w, http.StatusOK, "login", signedOut)
	})
	mux.HandleFunc("POST /dashboard/sandbox", func(w http.ResponseWriter, r *http.Request) {
		s.SignedIn = true
		to(w, r, "")
	})
	mux.HandleFunc("POST /dashboard/signin", func(w http.ResponseWriter, r *http.Request) {
		given := strings.TrimSpace(r.FormValue("api_key"))
		if !slices.ContainsFunc(s.Keys, func(k key) bool { return k.Secret == given }) {
			v := signedOut
			v.Message = "That API key is not valid."
			ui.Render(w, http.StatusUnauthorized, "login", v)
			return
		}
		s.SignedIn = true
		to(w, r, "")
	})
	mux.HandleFunc("POST /dashboard/signout", func(w http.ResponseWriter, r *http.Request) {
		s.SignedIn = false
		to(w, r, "login")
	})
	for pattern, p := range s.pages() {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if !s.SignedIn {
				to(w, r, "login")
				return
			}
			s.advance()
			title, name, data, redirect, err := p(w, r)
			v := ui.View{Title: title, Page: name, Merchant: merchantName, DemoKey: Key, Data: data}
			var pe *payment.Error
			switch {
			case errors.As(err, &pe):
				v.Title, v.Message = "Request not completed", pe.Message
				ui.Render(w, http.StatusBadRequest, "problem", v)
			case err != nil:
				v.Title, v.Message = "Request not completed", "Something went wrong."
				ui.Render(w, http.StatusInternalServerError, "problem", v)
			case name == "":
				to(w, r, redirect)
			default:
				ui.Render(w, http.StatusOK, name, v)
			}
		})
	}
	return mux
}

func (s *State) pages() map[string]page {
	show := func(title, name string, data any) (string, string, any, string, error) {
		return title, name, data, "", nil
	}
	done := func(to string, err error) (string, string, any, string, error) { return "", "", nil, to, err }
	// with runs an action on the payment named in the path and returns to it.
	with := func(fn func(*http.Request, *payment.Payment) error) page {
		return func(_ http.ResponseWriter, r *http.Request) (string, string, any, string, error) {
			p := s.find(r.PathValue("id"))
			if p == nil {
				return done("", payment.ErrNotFound)
			}
			return done("payments/"+p.ID, fn(r, p))
		}
	}
	webhooks := func(secret string) (string, string, any, string, error) {
		return show("Webhooks", "webhooks", map[string]any{"Endpoints": s.Endpoints, "Deliveries": s.Deliveries, "Events": s.Events, "Secret": secret})
	}
	keys := func(secret string) (string, string, any, string, error) {
		return show("API keys", "keys", map[string]any{"Keys": s.Keys, "Secret": secret})
	}
	secret := func(prefix string) string { return prefix + s.id("x")[2:] + s.id("x")[2:] }

	return map[string]page{
		"GET /dashboard/{$}": func(http.ResponseWriter, *http.Request) (string, string, any, string, error) {
			counts := map[string]int{}
			for _, p := range s.Payments {
				counts[p.Status]++
			}
			return show("Overview", "overview", ui.Overview{Balances: s.balances(), Payments: s.filtered(all, 8), Counts: counts, Worker: true})
		},
		"GET /dashboard/payments": func(_ http.ResponseWriter, r *http.Request) (string, string, any, string, error) {
			status := r.URL.Query().Get("status")
			return show("Payments", "payments", s.filtered(func(p payment.Payment) bool { return status == "" || p.Status == status }, keep))
		},
		"POST /dashboard/payments": func(_ http.ResponseWriter, r *http.Request) (string, string, any, string, error) {
			amount, err := ui.ParseAmount(r.FormValue("amount"), r.FormValue("currency"))
			if err != nil {
				return done("", err)
			}
			p, err := s.create(amount, r.FormValue("currency"), r.FormValue("rail"), r.FormValue("description"))
			if err != nil {
				return done("", err)
			}
			return done("payments/"+p.ID, nil)
		},
		"GET /dashboard/payments/{id}": func(_ http.ResponseWriter, r *http.Request) (string, string, any, string, error) {
			p := s.find(r.PathValue("id"))
			if p == nil {
				return done("", payment.ErrNotFound)
			}
			var refunds []payment.Refund
			refs := []string{"payment:" + p.ID}
			for _, ref := range s.Refunds {
				if ref.PaymentID == p.ID {
					refunds, refs = append(refunds, ref), append(refs, "refund:"+ref.ID)
				}
			}
			var entries []ledger.Entry
			for _, e := range s.Entries {
				if slices.Contains(refs, e.SourceRef) {
					entries = append(entries, e)
				}
			}
			return show("Payment "+p.ID, "payment", map[string]any{"P": *p, "Refunds": refunds, "Entries": entries,
				"Methods": payment.Methods, "Open": open(p), "CanSimulate": p.Rail == chain.RailSim})
		},
		"POST /dashboard/payments/{id}/confirm": with(func(r *http.Request, p *payment.Payment) error {
			return s.confirm(p, r.FormValue("payment_method"))
		}),
		"POST /dashboard/payments/{id}/refund": with(func(r *http.Request, p *payment.Payment) error {
			var amount int64 // zero refunds the remainder
			if raw := r.FormValue("amount"); raw != "" {
				var err error
				if amount, err = ui.ParseAmount(raw, p.Currency); err != nil {
					return err
				}
			}
			if r.FormValue("refunded") != strconv.FormatInt(p.RefundedAmount, 10) {
				return invalid("The payment changed. Reload it and try again.")
			}
			return s.refund(p, amount, r.FormValue("reason"))
		}),
		"POST /dashboard/payments/{id}/chain-pay": with(func(_ *http.Request, p *payment.Payment) error { return s.chainPay(p) }),
		"GET /dashboard/ledger": func(_ http.ResponseWriter, r *http.Request) (string, string, any, string, error) {
			before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
			var entries []ledger.Entry
			for _, e := range s.Entries {
				if (before == 0 || e.ID < before) && len(entries) < 50 {
					entries = append(entries, e)
				}
			}
			var older int64
			if len(entries) == 50 {
				older = entries[49].ID
			}
			return show("Ledger", "ledger", map[string]any{"Balances": s.balances(), "Entries": entries, "Older": older})
		},
		"GET /dashboard/webhooks": func(http.ResponseWriter, *http.Request) (string, string, any, string, error) { return webhooks("") },
		"POST /dashboard/webhooks": func(_ http.ResponseWriter, r *http.Request) (string, string, any, string, error) {
			u, err := url.Parse(r.FormValue("url"))
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || len(u.String()) > 2000 || len(s.Endpoints) >= 10 {
				return done("", invalid("Enter an http or https URL. The demo keeps at most 10 endpoints."))
			}
			s.addEndpoint(u.String())
			return webhooks(secret("whsec_"))
		},
		"POST /dashboard/webhooks/{id}/rotate": func(http.ResponseWriter, *http.Request) (string, string, any, string, error) {
			return webhooks(secret("whsec_"))
		},
		"POST /dashboard/webhooks/{id}/disable": func(_ http.ResponseWriter, r *http.Request) (string, string, any, string, error) {
			for i := range s.Endpoints {
				if s.Endpoints[i].ID == r.PathValue("id") {
					s.Endpoints[i].Enabled = false
				}
			}
			return done("webhooks", nil)
		},
		"POST /dashboard/events/{id}/replay": func(_ http.ResponseWriter, r *http.Request) (string, string, any, string, error) {
			for _, e := range s.Events {
				if e.ID == r.PathValue("id") {
					s.deliver(e, true)
					break
				}
			}
			return done("webhooks", nil)
		},
		"GET /dashboard/reconciliation": func(http.ResponseWriter, *http.Request) (string, string, any, string, error) {
			return show("Reconciliation", "reconciliation", s.Runs)
		},
		"POST /dashboard/reconciliation": func(http.ResponseWriter, *http.Request) (string, string, any, string, error) {
			s.reconcile()
			return done("reconciliation", nil)
		},
		"GET /dashboard/testnet": func(http.ResponseWriter, *http.Request) (string, string, any, string, error) {
			return show("Chain activity", "testnet", map[string]any{"Rails": map[string]string{chain.RailSim: contract},
				"Payments": s.filtered(func(p payment.Payment) bool { return p.Crypto != nil }, keep)})
		},
		"GET /dashboard/keys": func(http.ResponseWriter, *http.Request) (string, string, any, string, error) { return keys("") },
		"POST /dashboard/keys": func(http.ResponseWriter, *http.Request) (string, string, any, string, error) {
			if len(s.Keys) >= 10 {
				return done("", invalid("The demo keeps at most 10 keys."))
			}
			created := secret("lg_test_")
			s.newKey(created)
			return keys(created)
		},
		"POST /dashboard/keys/{id}/revoke": func(_ http.ResponseWriter, r *http.Request) (string, string, any, string, error) {
			// The public key stays, so that the next sign-in always works.
			s.Keys = slices.DeleteFunc(s.Keys, func(k key) bool { return k.ID == r.PathValue("id") && k.Secret != Key })
			return done("keys", nil)
		},
		"GET /dashboard/docs": func(http.ResponseWriter, *http.Request) (string, string, any, string, error) {
			return show("Integration guide", "docs", nil)
		},
	}
}
