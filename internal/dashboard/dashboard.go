// Package dashboard serves the developer dashboard as server-rendered HTML.
package dashboard

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"ledgergate/internal/chain"
	"ledgergate/internal/dashboard/ui"
	"ledgergate/internal/httpapi"
	"ledgergate/internal/ledger"
	"ledgergate/internal/payment"
	"ledgergate/internal/recon"
	"ledgergate/internal/store"

	"github.com/jackc/pgx/v5"
)

const cookieName = "lg_session"

type Dashboard struct {
	API          *httpapi.Server
	CookieSecure bool
	// DemoWebhookURL and DemoWebhookSecret connect new sandboxes to the local receiver.
	DemoWebhookURL    string
	DemoWebhookSecret string
}

type page func(w http.ResponseWriter, r *http.Request, merchantID string) (title, template string, data any, err error)

func (d Dashboard) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /dashboard/static/", http.StripPrefix("/dashboard/static/", http.FileServerFS(ui.Static())))
	mux.HandleFunc("GET /dashboard/login", func(w http.ResponseWriter, _ *http.Request) {
		render(w, http.StatusOK, "login", ui.View{Title: "Developer sandbox"})
	})
	mux.HandleFunc("POST /dashboard/sandbox", d.openSandbox)
	mux.HandleFunc("POST /dashboard/signin", d.signIn)
	mux.HandleFunc("POST /dashboard/signout", d.signOut)

	for pattern, p := range d.pages() {
		mux.HandleFunc(pattern, d.signedIn(p))
	}
	return http.NewCrossOriginProtection().Handler(mux)
}

func (d Dashboard) signedIn(p page) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var merchantID string
		cookie, err := r.Cookie(cookieName)
		if err == nil {
			merchantID, err = d.API.Merchants.Session(r.Context(), cookie.Value)
		}
		if err != nil {
			http.Redirect(w, r, "/dashboard/login", http.StatusSeeOther)
			return
		}
		m, err := d.API.Merchants.Get(r.Context(), merchantID)
		if err != nil {
			failed(w, r, err)
			return
		}
		title, name, data, err := p(w, r, merchantID)
		if err != nil {
			failed(w, r, err)
			return
		}
		if name != "" {
			render(w, http.StatusOK, name, ui.View{Title: title, Page: name, Merchant: m.Name, Data: data})
		}
	}
}

func render(w http.ResponseWriter, status int, name string, v ui.View) {
	ui.Render(w, status, name, v)
}

// failed shows messages meant for users and hides everything else.
func failed(w http.ResponseWriter, r *http.Request, err error) {
	var pe *payment.Error
	message, status := "Something went wrong. The details are in the server log.", http.StatusInternalServerError
	switch {
	case errors.As(err, &pe):
		message, status = pe.Message, http.StatusBadRequest
	case httpapi.BadText(err):
		message, status = "The text contains characters that cannot be stored.", http.StatusBadRequest
	case httpapi.UserError(err):
		message, status = err.Error(), http.StatusBadRequest
	default:
		slog.ErrorContext(r.Context(), "dashboard", "error", err)
	}
	render(w, status, "problem", ui.View{Title: "Request not completed", Message: message})
}

func (d Dashboard) start(w http.ResponseWriter, r *http.Request, merchantID string) {
	token, err := d.API.Merchants.NewSession(r.Context(), merchantID)
	if err != nil {
		failed(w, r, err)
		return
	}
	// #nosec G124 -- Secure is on unless plain-http local development turns it off.
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: token, Path: "/dashboard/", HttpOnly: true,
		Secure: d.CookieSecure, SameSite: http.SameSiteStrictMode, MaxAge: 12 * 3600})
	http.Redirect(w, r, "/dashboard/", http.StatusSeeOther)
}

func (d Dashboard) signIn(w http.ResponseWriter, r *http.Request) {
	merchantID, _, err := d.API.Merchants.Authenticate(r.Context(), strings.TrimSpace(r.FormValue("api_key")))
	if err != nil {
		render(w, http.StatusUnauthorized, "login", ui.View{Title: "Developer sandbox", Message: "That API key is not valid."})
		return
	}
	d.start(w, r, merchantID)
}

func (d Dashboard) signOut(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(cookieName); err == nil {
		if err := d.API.Merchants.EndSession(r.Context(), cookie.Value); err != nil {
			failed(w, r, err)
			return
		}
	}
	// #nosec G124 -- clears the cookie; there is no value to protect.
	http.SetCookie(w, &http.Cookie{Name: cookieName, Path: "/dashboard/", MaxAge: -1})
	http.Redirect(w, r, "/dashboard/login", http.StatusSeeOther)
}

func (d Dashboard) openSandbox(w http.ResponseWriter, r *http.Request) {
	if !d.API.AllowSignup(r) {
		render(w, http.StatusTooManyRequests, "problem", ui.View{Title: "Slow down", Message: "Too many new sandboxes. Try again in a minute."})
		return
	}
	id, err := d.seed(r.Context())
	if err != nil {
		failed(w, r, err)
		return
	}
	d.start(w, r, id)
}

func (d Dashboard) pages() map[string]page {
	s := d.API
	db := s.DB
	// done redirects after a successful action.
	done := func(w http.ResponseWriter, r *http.Request, to string, err error) (string, string, any, error) {
		if err == nil {
			http.Redirect(w, r, "/dashboard/"+to, http.StatusSeeOther)
		}
		return "", "", nil, err
	}
	tx := func(r *http.Request, fn func(pgx.Tx) error) error { return store.Tx(r.Context(), db, fn) }
	const actor = "dashboard"

	return map[string]page{
		"GET /dashboard/{$}": func(_ http.ResponseWriter, r *http.Request, m string) (string, string, any, error) {
			var o ui.Overview
			var err error
			if o.Balances, err = ledger.Balances(r.Context(), db, m); err != nil {
				return "", "", nil, err
			}
			if o.Payments, err = s.Payments.List(r.Context(), db, m, "", 8); err != nil {
				return "", "", nil, err
			}
			o.Counts = map[string]int{}
			rows, err := db.Query(r.Context(), `SELECT status, count(*) FROM payments WHERE merchant_id = $1 GROUP BY 1`, m)
			if err != nil {
				return "", "", nil, err
			}
			var status string
			var n int
			if _, err := pgx.ForEachRow(rows, []any{&status, &n}, func() error { o.Counts[status] = n; return nil }); err != nil {
				return "", "", nil, err
			}
			err = db.QueryRow(r.Context(), `SELECT EXISTS (SELECT 1 FROM worker_heartbeat
				WHERE seen_at > now() - interval '30 seconds')`).Scan(&o.Worker)
			return "Overview", "overview", o, err
		},
		"GET /dashboard/payments": func(_ http.ResponseWriter, r *http.Request, m string) (string, string, any, error) {
			list, err := s.Payments.List(r.Context(), db, m, r.URL.Query().Get("status"), 100)
			return "Payments", "payments", list, err
		},
		"POST /dashboard/payments": func(w http.ResponseWriter, r *http.Request, m string) (string, string, any, error) {
			amount, err := ui.ParseAmount(r.FormValue("amount"), r.FormValue("currency"))
			if err != nil {
				return "", "", nil, err
			}
			var p payment.Payment
			err = tx(r, func(t pgx.Tx) error {
				p, err = s.Payments.Create(r.Context(), t, m, payment.CreateParams{Amount: amount,
					Currency: r.FormValue("currency"), Rail: r.FormValue("rail"), Description: r.FormValue("description")})
				return err
			})
			return done(w, r, "payments/"+p.ID, err)
		},
		"GET /dashboard/payments/{id}": func(_ http.ResponseWriter, r *http.Request, m string) (string, string, any, error) {
			p, err := s.Payments.Get(r.Context(), db, m, r.PathValue("id"))
			if err != nil {
				return "", "", nil, err
			}
			refunds, err := s.Payments.Refunds(r.Context(), db, m, p.ID)
			if err != nil {
				return "", "", nil, err
			}
			var entries []ledger.Entry
			refs := []string{"payment:" + p.ID, "reversal:payment:" + p.ID}
			for _, ref := range refunds {
				refs = append(refs, "refund:"+ref.ID)
			}
			for _, ref := range refs {
				found, err := ledger.Entries(r.Context(), db, m, ledger.Filter{SourceRef: ref})
				if err != nil {
					return "", "", nil, err
				}
				entries = append(entries, found...)
			}
			return "Payment " + p.ID, "payment", map[string]any{"P": p, "Refunds": refunds, "Entries": entries,
				"Methods": payment.Methods, "Open": p.Status == payment.RequiresConfirmation || p.Status == payment.Pending,
				"CanSimulate": p.Rail == chain.RailSim || p.Rail == chain.RailAnvil}, nil
		},
		"POST /dashboard/payments/{id}/confirm": func(w http.ResponseWriter, r *http.Request, m string) (string, string, any, error) {
			id := r.PathValue("id")
			return done(w, r, "payments/"+id, tx(r, func(t pgx.Tx) error {
				_, err := s.Payments.Confirm(r.Context(), t, m, id, r.FormValue("payment_method"))
				return err
			}))
		},
		"POST /dashboard/payments/{id}/refund": func(w http.ResponseWriter, r *http.Request, m string) (string, string, any, error) {
			id := r.PathValue("id")
			p, err := s.Payments.Get(r.Context(), db, m, id)
			if err != nil {
				return "", "", nil, err
			}
			var amount int64 // zero refunds the remainder
			if raw := r.FormValue("amount"); raw != "" {
				if amount, err = ui.ParseAmount(raw, p.Currency); err != nil {
					return "", "", nil, err
				}
			}
			// The form carries the remainder it was rendered with, so a double submit is refused.
			return done(w, r, "payments/"+id, tx(r, func(t pgx.Tx) error {
				// Locked, so that a concurrent submit of the same form sees the new total.
				current, err := s.Payments.Lock(r.Context(), t, m, id)
				if err != nil {
					return err
				}
				if r.FormValue("refunded") != strconv.FormatInt(current.RefundedAmount, 10) {
					return &payment.Error{Code: "invalid_state", Message: "The payment changed. Reload it and try again."}
				}
				_, err = s.Payments.Refund(r.Context(), t, m, actor, id, amount, r.FormValue("reason"))
				return err
			}))
		},
		"POST /dashboard/payments/{id}/chain-pay": func(w http.ResponseWriter, r *http.Request, m string) (string, string, any, error) {
			id := r.PathValue("id")
			_, err := s.PayTestChain(r.Context(), m, id, 0)
			return done(w, r, "payments/"+id, err)
		},
		"GET /dashboard/ledger": func(_ http.ResponseWriter, r *http.Request, m string) (string, string, any, error) {
			balances, err := ledger.Balances(r.Context(), db, m)
			if err != nil {
				return "", "", nil, err
			}
			before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
			entries, err := ledger.Entries(r.Context(), db, m, ledger.Filter{Limit: 50, BeforeID: before})
			var older int64
			if len(entries) == 50 {
				older = entries[49].ID
			}
			return "Ledger", "ledger", map[string]any{"Balances": balances, "Entries": entries, "Older": older}, err
		},
		"GET /dashboard/webhooks": func(_ http.ResponseWriter, r *http.Request, m string) (string, string, any, error) {
			data, err := d.webhookData(r, m, "")
			return "Webhooks", "webhooks", data, err
		},
		"POST /dashboard/webhooks": func(_ http.ResponseWriter, r *http.Request, m string) (string, string, any, error) {
			_, secret, err := s.Webhooks.Create(r.Context(), m, actor, r.FormValue("url"), "")
			if err != nil {
				return "", "", nil, err
			}
			data, err := d.webhookData(r, m, secret)
			return "Webhooks", "webhooks", data, err
		},
		"POST /dashboard/webhooks/{id}/rotate": func(_ http.ResponseWriter, r *http.Request, m string) (string, string, any, error) {
			secret, err := s.Webhooks.Rotate(r.Context(), m, actor, r.PathValue("id"), 24*time.Hour)
			if err != nil {
				return "", "", nil, err
			}
			data, err := d.webhookData(r, m, secret)
			return "Webhooks", "webhooks", data, err
		},
		"POST /dashboard/webhooks/{id}/disable": func(w http.ResponseWriter, r *http.Request, m string) (string, string, any, error) {
			return done(w, r, "webhooks", s.Webhooks.Disable(r.Context(), m, actor, r.PathValue("id")))
		},
		"POST /dashboard/events/{id}/replay": func(w http.ResponseWriter, r *http.Request, m string) (string, string, any, error) {
			_, err := s.Webhooks.Replay(r.Context(), m, actor, r.PathValue("id"))
			return done(w, r, "webhooks", err)
		},
		"GET /dashboard/reconciliation": func(_ http.ResponseWriter, r *http.Request, m string) (string, string, any, error) {
			runs, err := recon.Runs(r.Context(), db, m)
			return "Reconciliation", "reconciliation", runs, err
		},
		"POST /dashboard/reconciliation": func(w http.ResponseWriter, r *http.Request, m string) (string, string, any, error) {
			_, err := recon.Execute(r.Context(), db, m)
			return done(w, r, "reconciliation", err)
		},
		"GET /dashboard/testnet": func(_ http.ResponseWriter, r *http.Request, m string) (string, string, any, error) {
			all, err := s.Payments.List(r.Context(), db, m, "", 100)
			if err != nil {
				return "", "", nil, err
			}
			var onChain []payment.Payment
			for _, p := range all {
				if p.Crypto != nil {
					onChain = append(onChain, p)
				}
			}
			rails := map[string]string{}
			for rail, client := range s.Payments.Chains {
				rails[rail] = client.Contract()
			}
			return "Chain activity", "testnet", map[string]any{"Payments": onChain, "Rails": rails}, nil
		},
		"GET /dashboard/keys": func(_ http.ResponseWriter, r *http.Request, m string) (string, string, any, error) {
			keys, err := s.Merchants.Keys(r.Context(), m)
			return "API keys", "keys", map[string]any{"Keys": keys}, err
		},
		"POST /dashboard/keys": func(_ http.ResponseWriter, r *http.Request, m string) (string, string, any, error) {
			_, secret, err := s.Merchants.CreateKey(r.Context(), m, actor)
			if err != nil {
				return "", "", nil, err
			}
			keys, err := s.Merchants.Keys(r.Context(), m)
			return "API keys", "keys", map[string]any{"Keys": keys, "Secret": secret}, err
		},
		"POST /dashboard/keys/{id}/revoke": func(w http.ResponseWriter, r *http.Request, m string) (string, string, any, error) {
			return done(w, r, "keys", s.Merchants.ExpireKey(r.Context(), m, actor, r.PathValue("id"), 0))
		},
		"GET /dashboard/docs": func(_ http.ResponseWriter, _ *http.Request, _ string) (string, string, any, error) {
			return "Integration guide", "docs", nil, nil
		},
	}
}

func (d Dashboard) webhookData(r *http.Request, merchantID, secret string) (map[string]any, error) {
	endpoints, err := d.API.Webhooks.Endpoints(r.Context(), merchantID)
	if err != nil {
		return nil, err
	}
	deliveries, err := d.API.Webhooks.Deliveries(r.Context(), merchantID)
	if err != nil {
		return nil, err
	}
	events, err := d.API.Webhooks.Events(r.Context(), merchantID)
	return map[string]any{"Endpoints": endpoints, "Deliveries": deliveries, "Events": events, "Secret": secret}, err
}
