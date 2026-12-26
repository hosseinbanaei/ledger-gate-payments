// Package ledger posts and reads double-entry journal entries. Entries are never
// changed after posting; corrections are made with reversal entries.
package ledger

import (
	"context"
	"errors"
	"fmt"
	"time"

	"ledgergate/internal/store"

	"github.com/jackc/pgx/v5"
)

// Account codes of a merchant's chart of accounts.
const (
	Clearing    = "processor_clearing" // funds held by the processor or contract
	Payable     = "merchant_payable"   // owed to the merchant
	FeeRevenue  = "fee_revenue"        // platform fees
	Unallocated = "unallocated_funds"  // money received above the requested amount
)

var accountTypes = map[string]string{
	Clearing: "asset", Payable: "liability", FeeRevenue: "revenue", Unallocated: "liability",
}

var ErrAlreadyPosted = errors.New("ledger: entry already posted")

type Line struct {
	Account string `json:"account"`
	Debit   int64  `json:"debit"`
	Credit  int64  `json:"credit"`
}

func Debit(account string, amount int64) Line  { return Line{Account: account, Debit: amount} }
func Credit(account string, amount int64) Line { return Line{Account: account, Credit: amount} }

type Entry struct {
	ID          int64     `json:"id"`
	MerchantID  string    `json:"-"`
	SourceRef   string    `json:"source_ref"`
	Description string    `json:"description"`
	Currency    string    `json:"currency"`
	Rail        string    `json:"rail"`
	ReversesID  *int64    `json:"reverses_id,omitempty"`
	PostedAt    time.Time `json:"posted_at"`
	Lines       []Line    `json:"lines"`
}

// Validate checks the rules that the database also enforces, to fail with a clear error.
func (e Entry) Validate() error {
	var debits, credits int64
	for _, l := range e.Lines {
		if _, ok := accountTypes[l.Account]; !ok {
			return fmt.Errorf("ledger: unknown account %q", l.Account)
		}
		if l.Debit < 0 || l.Credit < 0 || (l.Debit == 0) == (l.Credit == 0) {
			return errors.New("ledger: a line needs exactly one positive side")
		}
		debits += l.Debit
		credits += l.Credit
		if debits < 0 || credits < 0 {
			return errors.New("ledger: amount overflow")
		}
	}
	if len(e.Lines) < 2 || debits != credits {
		return fmt.Errorf("ledger: unbalanced entry: debits %d, credits %d", debits, credits)
	}
	return nil
}

// Post writes an entry inside the caller's transaction. SourceRef is unique per merchant,
// so the same business event can never be booked twice.
func Post(ctx context.Context, tx pgx.Tx, e Entry) (int64, error) {
	if err := e.Validate(); err != nil {
		return 0, err
	}
	var id int64
	err := tx.QueryRow(ctx, `INSERT INTO journal_entries (merchant_id, source_ref, description, reverses_id)
		VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING RETURNING id`,
		e.MerchantID, e.SourceRef, e.Description, e.ReversesID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrAlreadyPosted
	}
	if err != nil {
		return 0, err
	}
	for _, l := range e.Lines {
		if _, err := tx.Exec(ctx, `INSERT INTO ledger_accounts (merchant_id, code, type, currency, rail)
			VALUES ($1, $2, $3, $4, $5) ON CONFLICT DO NOTHING`,
			e.MerchantID, l.Account, accountTypes[l.Account], e.Currency, e.Rail); err != nil {
			return 0, err
		}
		direction, amount := "debit", l.Debit
		if l.Credit > 0 {
			direction, amount = "credit", l.Credit
		}
		if _, err := tx.Exec(ctx, `INSERT INTO journal_lines (entry_id, account_id, direction, amount)
			SELECT $1, id, $2, $3 FROM ledger_accounts
			WHERE merchant_id = $4 AND code = $5 AND currency = $6 AND rail = $7`,
			id, direction, amount, e.MerchantID, l.Account, e.Currency, e.Rail); err != nil {
			return 0, err
		}
	}
	return id, nil
}

// Reverse posts the mirror image of an entry. An entry can be reversed only once.
func Reverse(ctx context.Context, tx pgx.Tx, merchantID, sourceRef, description string) (int64, error) {
	found, err := Entries(ctx, tx, merchantID, Filter{SourceRef: sourceRef})
	if err != nil {
		return 0, err
	}
	if len(found) != 1 {
		return 0, fmt.Errorf("ledger: no entry %q to reverse", sourceRef)
	}
	e := found[0]
	for i, l := range e.Lines {
		e.Lines[i].Debit, e.Lines[i].Credit = l.Credit, l.Debit
	}
	e.ReversesID, e.SourceRef, e.Description = &found[0].ID, "reversal:"+sourceRef, description
	return Post(ctx, tx, e)
}

type Filter struct {
	SourceRef string
	BeforeID  int64
	Limit     int
}

// Entries returns a merchant's entries with their lines, newest first.
func Entries(ctx context.Context, q store.Querier, merchantID string, f Filter) ([]Entry, error) {
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	rows, err := q.Query(ctx, `
		WITH page AS (
			SELECT * FROM journal_entries
			WHERE merchant_id = $1 AND ($2 = '' OR source_ref = $2) AND ($3 = 0 OR id < $3)
			ORDER BY id DESC LIMIT $4)
		SELECT e.id, e.source_ref, e.description, e.reverses_id, e.posted_at,
		       a.code, a.currency, a.rail, l.direction, l.amount
		FROM page e JOIN journal_lines l ON l.entry_id = e.id JOIN ledger_accounts a ON a.id = l.account_id
		ORDER BY e.id DESC, l.id`, merchantID, f.SourceRef, f.BeforeID, f.Limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Entry{}
	for rows.Next() {
		e := Entry{MerchantID: merchantID}
		var account, direction string
		var amount int64
		if err := rows.Scan(&e.ID, &e.SourceRef, &e.Description, &e.ReversesID, &e.PostedAt,
			&account, &e.Currency, &e.Rail, &direction, &amount); err != nil {
			return nil, err
		}
		if len(out) == 0 || out[len(out)-1].ID != e.ID {
			out = append(out, e)
		}
		line := Debit(account, amount)
		if direction == "credit" {
			line = Credit(account, amount)
		}
		out[len(out)-1].Lines = append(out[len(out)-1].Lines, line)
	}
	return out, rows.Err()
}

type Balance struct {
	Account  string `json:"account"`
	Type     string `json:"type"`
	Currency string `json:"currency"`
	Rail     string `json:"rail"`
	Debits   int64  `json:"debits"`
	Credits  int64  `json:"credits"`
	Balance  int64  `json:"balance"` // positive on the account's normal side
}

// Balances derives every balance from the journal lines; no running totals are stored.
func Balances(ctx context.Context, q store.Querier, merchantID string) ([]Balance, error) {
	rows, err := q.Query(ctx, `
		SELECT a.code, a.type, a.currency, a.rail,
		       coalesce(sum(l.amount) FILTER (WHERE l.direction = 'debit'), 0)::bigint,
		       coalesce(sum(l.amount) FILTER (WHERE l.direction = 'credit'), 0)::bigint
		FROM ledger_accounts a LEFT JOIN journal_lines l ON l.account_id = a.id
		WHERE a.merchant_id = $1
		GROUP BY a.id ORDER BY a.currency, a.rail, a.code`, merchantID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Balance, error) {
		var b Balance
		err := row.Scan(&b.Account, &b.Type, &b.Currency, &b.Rail, &b.Debits, &b.Credits)
		b.Balance = b.Credits - b.Debits
		if b.Type == "asset" || b.Type == "expense" {
			b.Balance = -b.Balance
		}
		return b, err
	})
}
