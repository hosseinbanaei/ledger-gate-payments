// Package recon compares the ledger with what the processor and chains report.
package recon

import (
	"context"
	"encoding/json"
	"time"

	"ledgergate/internal/store"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Issue struct {
	Kind      string `json:"kind"`
	Reference string `json:"reference"`
	Currency  string `json:"currency"`
	Ledger    int64  `json:"ledger_amount"`
	External  int64  `json:"external_amount"`
}

type Run struct {
	ID        int64     `json:"id"`
	Checked   int       `json:"checked"`
	Issues    []Issue   `json:"issues"`
	CreatedAt time.Time `json:"created_at"`
}

// movements is the net change of the clearing account per business reference, next to the
// processor's figure for the same reference. A reversal cancels the entry it reverses.
const movements = `
WITH books AS (
	SELECT regexp_replace(e.source_ref, '^(reversal:)?(payment|refund):', '') AS ref, max(a.currency) AS currency,
	       sum(CASE l.direction WHEN 'debit' THEN l.amount ELSE -l.amount END)::bigint AS amount
	FROM journal_entries e
	JOIN journal_lines l ON l.entry_id = e.id
	JOIN ledger_accounts a ON a.id = l.account_id AND a.code = 'processor_clearing'
	WHERE e.merchant_id = $1
	GROUP BY 1
), external AS (
	SELECT ref, currency, amount FROM processor_records WHERE merchant_id = $1
)
SELECT coalesce(b.ref, x.ref), coalesce(b.currency, x.currency), coalesce(b.amount, 0), coalesce(x.amount, 0)
FROM books b FULL JOIN external x USING (ref)`

// invariants are internal consistency rules; each returns the rows that break one.
var invariants = []struct{ kind, sql string }{
	{"trial_balance", `
		SELECT a.currency || '/' || a.rail, a.currency,
		       sum(CASE l.direction WHEN 'debit' THEN l.amount ELSE -l.amount END)::bigint, 0::bigint
		FROM ledger_accounts a JOIN journal_lines l ON l.account_id = a.id
		WHERE a.merchant_id = $1
		GROUP BY a.currency, a.rail
		HAVING sum(CASE l.direction WHEN 'debit' THEN l.amount ELSE -l.amount END) <> 0`},
	{"payment_without_entry", `
		SELECT p.id, p.currency, 0::bigint, p.amount FROM payments p
		WHERE p.merchant_id = $1 AND p.status = 'succeeded' AND NOT EXISTS (
			SELECT 1 FROM journal_entries e WHERE e.merchant_id = p.merchant_id AND e.source_ref = 'payment:' || p.id)`},
	{"refund_total_mismatch", `
		SELECT p.id, p.currency, coalesce(sum(r.amount), 0)::bigint, p.refunded_amount FROM payments p
		LEFT JOIN refunds r ON r.payment_id = p.id
		WHERE p.merchant_id = $1
		GROUP BY p.id HAVING coalesce(sum(r.amount), 0) <> p.refunded_amount`},
}

// Execute reconciles one merchant against a consistent snapshot and stores the result.
func Execute(ctx context.Context, db *pgxpool.Pool, merchantID string) (run Run, err error) {
	run.Issues = []Issue{}
	err = pgx.BeginTxFunc(ctx, db, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(tx pgx.Tx) error {
		var ref, currency string
		var books, external int64
		rows, err := tx.Query(ctx, movements, merchantID)
		if err != nil {
			return err
		}
		if _, err := pgx.ForEachRow(rows, []any{&ref, &currency, &books, &external}, func() error {
			run.Checked++
			if books == external {
				return nil
			}
			kind := "amount_mismatch"
			switch {
			case external == 0:
				kind = "missing_in_processor"
			case books == 0:
				kind = "missing_in_ledger"
			}
			run.Issues = append(run.Issues, Issue{kind, ref, currency, books, external})
			return nil
		}); err != nil {
			return err
		}
		for _, check := range invariants {
			rows, err := tx.Query(ctx, check.sql, merchantID)
			if err != nil {
				return err
			}
			if _, err := pgx.ForEachRow(rows, []any{&ref, &currency, &books, &external}, func() error {
				run.Issues = append(run.Issues, Issue{check.kind, ref, currency, books, external})
				return nil
			}); err != nil {
				return err
			}
		}
		issues, err := json.Marshal(run.Issues)
		if err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO reconciliation_runs (merchant_id, checked, issues)
			VALUES ($1, $2, $3) RETURNING id, created_at`, merchantID, run.Checked, issues).Scan(&run.ID, &run.CreatedAt)
	})
	return run, err
}

func Runs(ctx context.Context, q store.Querier, merchantID string) ([]Run, error) {
	rows, err := q.Query(ctx, `SELECT id, checked, issues, created_at FROM reconciliation_runs
		WHERE merchant_id = $1 ORDER BY id DESC LIMIT 20`, merchantID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Run])
}
