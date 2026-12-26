package dashboard

import (
	"context"

	"ledgergate/internal/chain"
	"ledgergate/internal/payment"
	"ledgergate/internal/recon"
	"ledgergate/internal/store"

	"github.com/jackc/pgx/v5"
)

// seed creates an isolated sandbox merchant with sample activity, produced through the same
// services the API uses.
func (d Dashboard) seed(ctx context.Context) (string, error) {
	s := d.API
	m, _, err := s.Merchants.Register(ctx, "Northwind Sandbox", "sandbox@example.com", true)
	if err != nil {
		return "", err
	}
	if d.DemoWebhookURL != "" {
		if _, _, err := s.Webhooks.Create(ctx, m.ID, "sandbox", d.DemoWebhookURL, d.DemoWebhookSecret); err != nil {
			return "", err
		}
	}
	samples := []struct {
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
	}
	err = store.Tx(ctx, s.DB, func(tx pgx.Tx) error {
		for _, x := range samples {
			p, err := s.Payments.Create(ctx, tx, m.ID, payment.CreateParams{Amount: x.amount, Currency: x.currency, Description: x.description})
			if err != nil {
				return err
			}
			if _, err := s.Payments.Confirm(ctx, tx, m.ID, p.ID, x.method); err != nil {
				return err
			}
			if x.refund > 0 {
				if _, err := s.Payments.Refund(ctx, tx, m.ID, "sandbox", p.ID, x.refund, "Partial refund example"); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	var chainPayment string
	err = store.Tx(ctx, s.DB, func(tx pgx.Tx) error {
		p, err := s.Payments.Create(ctx, tx, m.ID, payment.CreateParams{Amount: 25_000_000, Currency: "ETH",
			Rail: chain.RailSim, Description: "Simulated chain checkout"})
		chainPayment = p.ID
		return err
	})
	if err != nil {
		return "", err
	}
	if _, err := s.PayTestChain(ctx, m.ID, chainPayment, 0); err != nil {
		return "", err
	}
	_, err = recon.Execute(ctx, s.DB, m.ID)
	return m.ID, err
}
