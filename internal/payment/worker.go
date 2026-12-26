package payment

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"ledgergate/internal/chain"
	"ledgergate/internal/ledger"
	"ledgergate/internal/store"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const batch = 100

// ResolveDue completes pending simulator payments and expires abandoned ones.
func (s Service) ResolveDue(ctx context.Context, db *pgxpool.Pool) (int, error) {
	done := 0
	for ; done < batch; done++ {
		err := store.Tx(ctx, db, func(tx pgx.Tx) error {
			p, err := s.one(ctx, tx, `WHERE p.rail = 'simulator' AND p.status IN ('requires_confirmation', 'pending')
				AND (p.resolve_at <= now() OR p.expires_at <= now())
				ORDER BY p.created_at LIMIT 1 FOR UPDATE OF p SKIP LOCKED`)
			if err != nil {
				return err
			}
			if p.Status == Pending && p.PaymentMethod == "tok_pending" && time.Now().Before(p.ExpiresAt) {
				_, err = s.succeed(ctx, tx, p, p.Amount, p.Amount)
				return err
			}
			_, err = s.finish(ctx, tx, p, Expired, "")
			return err
		})
		if errors.Is(err, ErrNotFound) {
			break
		}
		if err != nil {
			return done, err
		}
	}
	return done, nil
}

type watched struct {
	ID, MerchantID, Rail string
	Reference            []byte
	Start                int64
}

// WatchChains advances every chain payment that is not final yet.
func (s Service) WatchChains(ctx context.Context, db *pgxpool.Pool) error {
	// shortcut: one log query per open payment; scan block ranges with a cursor when volume grows.
	rows, err := db.Query(ctx, `SELECT p.id, p.merchant_id, p.rail, c.reference, c.start_block
		FROM payments p JOIN crypto_payments c ON c.payment_id = p.id
		WHERE p.status IN ('requires_confirmation', 'pending', 'succeeded') AND NOT c.final
		ORDER BY random() LIMIT $1`, batch)
	if err != nil {
		return err
	}
	open, err := pgx.CollectRows(rows, pgx.RowToStructByPos[watched])
	if err != nil {
		return err
	}
	var failures []error
	for _, w := range open {
		client, ok := s.Chains[w.Rail]
		if !ok {
			continue
		}
		if err := s.observe(ctx, db, client, w); err != nil {
			failures = append(failures, fmt.Errorf("payment %s: %w", w.ID, err))
		}
	}
	return errors.Join(failures...)
}

// finalDepth is how deep a transaction must be before it is no longer re-checked.
func (s Service) finalDepth() int { return max(s.Confirmations*4, 20) }

func (s Service) observe(ctx context.Context, db *pgxpool.Pool, client chain.Client, w watched) error {
	head, err := client.Head(ctx)
	if err != nil {
		return err
	}
	logs, err := client.Payments(ctx, [32]byte(w.Reference), uint64(w.Start), head)
	if err != nil {
		return err
	}
	var total, confirmed int64
	var txHash string
	var block uint64
	depth := 0
	for _, l := range logs {
		if l.Block > head {
			continue
		}
		n := int(head - l.Block + 1)
		total += l.Amount
		if n >= s.Confirmations {
			confirmed += l.Amount
		}
		if txHash == "" {
			txHash, block, depth = l.TxHash, l.Block, n
		}
	}

	return store.Tx(ctx, db, func(tx pgx.Tx) error {
		p, err := s.Lock(ctx, tx, w.MerchantID, w.ID)
		if err != nil {
			return err
		}
		var seenBlock int64
		if err := tx.QueryRow(ctx, `SELECT block_number FROM crypto_payments WHERE payment_id = $1`, p.ID).
			Scan(&seenBlock); err != nil {
			return err
		}
		update := func(final bool) error {
			_, err := tx.Exec(ctx, `UPDATE crypto_payments SET received = $2, confirmations = $3, tx_hash = $4,
				block_number = $5, final = $6 WHERE payment_id = $1`,
				p.ID, total, min(depth, s.finalDepth()), txHash, int64(block), final)
			return err
		}
		expired := !time.Now().Before(p.ExpiresAt)

		switch p.Status {
		case Succeeded:
			if confirmed >= p.Amount {
				if err := update(depth >= s.finalDepth()); err != nil {
					return err
				}
				return record(ctx, tx, p.ID, p, total)
			}
			// A node lagging behind must not look like a reorganisation.
			if total >= p.Amount || head < uint64(seenBlock)+uint64(s.Confirmations) {
				return nil
			}
			slog.WarnContext(ctx, "chain reorganisation removed a confirmed payment", "payment", p.ID)
			if _, err := ledger.Reverse(ctx, tx, p.MerchantID, "payment:"+p.ID, "Chain reorganisation"); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM processor_records WHERE ref = $1`, p.ID); err != nil {
				return err
			}
			if err := update(true); err != nil {
				return err
			}
			_, err = s.finish(ctx, tx, p, Reversed, "chain_reorganisation")
			return err

		case RequiresConfirmation, Pending:
			if confirmed >= p.Amount {
				if err := update(false); err != nil {
					return err
				}
				_, err = s.succeed(ctx, tx, p, confirmed, total)
				return err
			}
			// Keep waiting for confirmations of a full payment, even past the deadline.
			if expired && total < p.Amount {
				if err := update(true); err != nil {
					return err
				}
				if total > 0 {
					if err := record(ctx, tx, p.ID, p, total); err != nil {
						return err
					}
				}
				_, err = s.finish(ctx, tx, p, Expired, "")
				return err
			}
			if err := update(false); err != nil {
				return err
			}
			status := RequiresConfirmation
			if total > 0 {
				status = Pending
			}
			if status == p.Status {
				return nil
			}
			if _, err := tx.Exec(ctx, `UPDATE payments SET status = $2, updated_at = now() WHERE id = $1`,
				p.ID, status); err != nil {
				return err
			}
			_, err = s.emit(ctx, tx, p.MerchantID, p.ID, "payment."+status)
			return err
		}
		return nil
	})
}
