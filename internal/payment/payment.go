// Package payment drives the payment lifecycle. Every state change posts its ledger
// entry and emits its event in the same transaction.
package payment

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"time"

	"ledgergate/internal/chain"
	"ledgergate/internal/ledger"
	"ledgergate/internal/money"
	"ledgergate/internal/store"
	"ledgergate/internal/webhook"

	"github.com/jackc/pgx/v5"
)

const RailSimulator = "simulator"

// Payment statuses.
const (
	RequiresConfirmation = "requires_confirmation"
	Pending              = "pending"
	Succeeded            = "succeeded"
	Declined             = "declined"
	Failed               = "failed"
	Expired              = "expired"
	Reversed             = "reversed" // a confirmed chain transaction disappeared
)

// Methods are the simulator's payment method tokens.
var Methods = []string{
	"tok_success", "tok_decline", "tok_fail", "tok_pending", "tok_expire",
	"tok_settle_short", "tok_settle_missing",
}

// Error is a failure the API may show to the caller.
type Error struct{ Code, Message string }

func (e *Error) Error() string { return e.Message }

var (
	ErrNotFound = &Error{"not_found", "no such payment"}
	errState    = &Error{"invalid_state", "the payment is not in a state that allows this"}
)

func invalid(format string, args ...any) error {
	return &Error{"invalid_request", fmt.Sprintf(format, args...)}
}

type Crypto struct {
	Contract      string `json:"contract"`
	Reference     string `json:"reference"`
	Received      int64  `json:"received"`
	Confirmations int    `json:"confirmations"`
	Required      int    `json:"required_confirmations"`
	TxHash        string `json:"transaction_hash,omitempty"`
}

type Payment struct {
	ID             string    `json:"id"`
	MerchantID     string    `json:"-"`
	Amount         int64     `json:"amount"`
	Currency       string    `json:"currency"`
	Rail           string    `json:"rail"`
	Environment    string    `json:"environment"` // simulated, local_chain or testnet
	Status         string    `json:"status"`
	Description    string    `json:"description"`
	PaymentMethod  string    `json:"payment_method,omitempty"`
	FailureReason  string    `json:"failure_reason,omitempty"`
	Fee            int64     `json:"fee"`
	RefundedAmount int64     `json:"refunded_amount"`
	ExpiresAt      time.Time `json:"expires_at"`
	CreatedAt      time.Time `json:"created_at"`
	Crypto         *Crypto   `json:"crypto,omitempty"`
}

type Refund struct {
	ID        string    `json:"id"`
	PaymentID string    `json:"payment_id"`
	Amount    int64     `json:"amount"`
	Reason    string    `json:"reason,omitempty"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
}

type Service struct {
	FeeBPS        int
	PendingDelay  time.Duration
	Confirmations int
	// Chains maps a chain rail to its client; a rail is available only when present.
	Chains map[string]chain.Client
}

func environment(rail string) string {
	switch rail {
	case chain.RailSepolia:
		return "testnet"
	case chain.RailAnvil:
		return "local_chain"
	}
	return "simulated"
}

type CreateParams struct {
	Amount      int64  `json:"amount"`
	Currency    string `json:"currency"`
	Rail        string `json:"rail"`
	Description string `json:"description"`
	ExpiresIn   int    `json:"expires_in"` // seconds
}

func (s Service) Create(ctx context.Context, tx pgx.Tx, merchantID string, p CreateParams) (Payment, error) {
	if p.Rail == "" {
		p.Rail = RailSimulator
	}
	if p.ExpiresIn == 0 {
		p.ExpiresIn = 1800
	}
	switch {
	case p.Amount <= 0 || p.Amount > money.Max:
		return Payment{}, invalid("amount must be between 1 and %d minor units", money.Max)
	case !money.Supported(p.Currency):
		return Payment{}, invalid("unsupported currency")
	case len(p.Description) > 500:
		return Payment{}, invalid("description is limited to 500 characters")
	case p.ExpiresIn < 5 || p.ExpiresIn > 86400:
		return Payment{}, invalid("expires_in must be between 5 and 86400 seconds")
	case (p.Rail == RailSimulator) == (p.Currency == "ETH"):
		return Payment{}, invalid("ETH requires a chain rail, and chain rails accept only ETH")
	}

	var client chain.Client
	var head uint64
	if p.Rail != RailSimulator {
		var ok bool
		if client, ok = s.Chains[p.Rail]; !ok {
			return Payment{}, invalid("rail %q is not configured", p.Rail)
		}
		var err error
		if head, err = client.Head(ctx); err != nil {
			return Payment{}, fmt.Errorf("read chain head: %w", err)
		}
	}

	id := store.NewID("pay")
	if _, err := tx.Exec(ctx, `INSERT INTO payments (id, merchant_id, amount, currency, rail, status, description, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, now() + make_interval(secs => $8))`,
		id, merchantID, p.Amount, p.Currency, p.Rail, RequiresConfirmation, p.Description, p.ExpiresIn); err != nil {
		return Payment{}, err
	}
	if client != nil {
		reference := make([]byte, 32)
		_, _ = rand.Read(reference)
		if _, err := tx.Exec(ctx, `INSERT INTO crypto_payments (payment_id, reference, contract, start_block)
			VALUES ($1, $2, $3, $4)`, id, reference, client.Contract(), int64(head)); err != nil {
			return Payment{}, err
		}
	}
	return s.emit(ctx, tx, merchantID, id, "payment.created")
}

// Confirm submits a simulator payment with a test payment method.
func (s Service) Confirm(ctx context.Context, tx pgx.Tx, merchantID, id, method string) (Payment, error) {
	if !slices.Contains(Methods, method) {
		return Payment{}, invalid("payment_method must be one of %v", Methods)
	}
	p, err := s.Lock(ctx, tx, merchantID, id)
	if err != nil {
		return p, err
	}
	if p.Rail != RailSimulator || p.Status != RequiresConfirmation || !time.Now().Before(p.ExpiresAt) {
		return p, errState
	}
	p.PaymentMethod = method
	if _, err := tx.Exec(ctx, `UPDATE payments SET payment_method = $2 WHERE id = $1`, id, method); err != nil {
		return p, err
	}
	switch method {
	case "tok_decline":
		return s.finish(ctx, tx, p, Declined, "card_declined")
	case "tok_fail":
		return s.finish(ctx, tx, p, Failed, "processor_error")
	case "tok_pending", "tok_expire":
		// tok_expire has no resolution time, so it stays pending until it expires.
		var delay *time.Duration
		if method == "tok_pending" {
			delay = &s.PendingDelay
		}
		if _, err := tx.Exec(ctx, `UPDATE payments SET status = $2, resolve_at = now() + $3::interval, updated_at = now()
			WHERE id = $1`, id, Pending, delay); err != nil {
			return p, err
		}
		return s.emit(ctx, tx, merchantID, id, "payment.pending")
	}
	processor := p.Amount
	if method == "tok_settle_short" {
		processor--
	}
	if method == "tok_settle_missing" {
		processor = 0
	}
	return s.succeed(ctx, tx, p, p.Amount, processor)
}

// succeed books received funds. processorAmount is what the processor or chain reports;
// zero means it reports nothing.
func (s Service) succeed(ctx context.Context, tx pgx.Tx, p Payment, received, processorAmount int64) (Payment, error) {
	fee := money.Fee(p.Amount, s.FeeBPS)
	lines := []ledger.Line{ledger.Debit(ledger.Clearing, received), ledger.Credit(ledger.Payable, p.Amount-fee)}
	if fee > 0 {
		lines = append(lines, ledger.Credit(ledger.FeeRevenue, fee))
	}
	if received > p.Amount {
		lines = append(lines, ledger.Credit(ledger.Unallocated, received-p.Amount))
	}
	if _, err := ledger.Post(ctx, tx, ledger.Entry{MerchantID: p.MerchantID, SourceRef: "payment:" + p.ID,
		Description: "Payment captured", Currency: p.Currency, Rail: p.Rail, Lines: lines}); err != nil {
		return p, err
	}
	if processorAmount > 0 {
		if err := record(ctx, tx, p.ID, p, processorAmount); err != nil {
			return p, err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE payments SET fee = $2 WHERE id = $1`, p.ID, fee); err != nil {
		return p, err
	}
	return s.finish(ctx, tx, p, Succeeded, "")
}

func record(ctx context.Context, tx pgx.Tx, ref string, p Payment, amount int64) error {
	_, err := tx.Exec(ctx, `INSERT INTO processor_records (ref, merchant_id, amount, currency, rail)
		VALUES ($1, $2, $3, $4, $5) ON CONFLICT (ref) DO UPDATE SET amount = excluded.amount`,
		ref, p.MerchantID, amount, p.Currency, p.Rail)
	return err
}

func (s Service) finish(ctx context.Context, tx pgx.Tx, p Payment, status, reason string) (Payment, error) {
	if _, err := tx.Exec(ctx, `UPDATE payments SET status = $2, failure_reason = $3, resolve_at = NULL, updated_at = now()
		WHERE id = $1`, p.ID, status, reason); err != nil {
		return p, err
	}
	return s.emit(ctx, tx, p.MerchantID, p.ID, "payment."+status)
}

func (s Service) emit(ctx context.Context, tx pgx.Tx, merchantID, id, event string) (Payment, error) {
	p, err := s.Get(ctx, tx, merchantID, id)
	if err != nil {
		return p, err
	}
	return p, webhook.Emit(ctx, tx, merchantID, event, p)
}

func (s Service) Refund(ctx context.Context, tx pgx.Tx, merchantID, actor, paymentID string, amount int64, reason string) (Refund, error) {
	var r Refund
	p, err := s.Lock(ctx, tx, merchantID, paymentID)
	if err != nil {
		return r, err
	}
	if p.Status != Succeeded {
		return r, errState
	}
	if p.Rail != RailSimulator {
		return r, &Error{"unsupported", "on-chain refunds are not supported: the server holds no keys"}
	}
	remaining := p.Amount - p.RefundedAmount
	if amount == 0 {
		amount = remaining
	}
	if amount <= 0 || amount > remaining {
		return r, invalid("amount exceeds the refundable remainder of %d", remaining)
	}
	if len(reason) > 500 {
		return r, invalid("reason is limited to 500 characters")
	}
	r = Refund{ID: store.NewID("ref"), PaymentID: paymentID, Amount: amount, Reason: reason, Status: Succeeded}
	if err := tx.QueryRow(ctx, `INSERT INTO refunds (id, merchant_id, payment_id, amount, reason)
		VALUES ($1, $2, $3, $4, $5) RETURNING created_at`, r.ID, merchantID, paymentID, amount, reason).
		Scan(&r.CreatedAt); err != nil {
		return r, err
	}
	if _, err := ledger.Post(ctx, tx, ledger.Entry{MerchantID: merchantID, SourceRef: "refund:" + r.ID,
		Description: "Refund of " + paymentID, Currency: p.Currency, Rail: p.Rail,
		Lines: []ledger.Line{ledger.Debit(ledger.Payable, amount), ledger.Credit(ledger.Clearing, amount)}}); err != nil {
		return r, err
	}
	if _, err := tx.Exec(ctx, `UPDATE payments SET refunded_amount = refunded_amount + $2, updated_at = now()
		WHERE id = $1`, paymentID, amount); err != nil {
		return r, err
	}
	if err := record(ctx, tx, r.ID, p, -amount); err != nil {
		return r, err
	}
	if err := store.Audit(ctx, tx, merchantID, actor, "refund.created", r.ID); err != nil {
		return r, err
	}
	return r, webhook.Emit(ctx, tx, merchantID, "refund.succeeded", r)
}

const selectPayment = `SELECT p.id, p.merchant_id, p.amount, p.currency, p.rail, p.status, p.description,
	p.payment_method, p.failure_reason, p.fee, p.refunded_amount, p.expires_at, p.created_at,
	c.contract, c.reference, c.received, c.confirmations, c.tx_hash
	FROM payments p LEFT JOIN crypto_payments c ON c.payment_id = p.id `

func (s Service) scan(row pgx.CollectableRow) (Payment, error) {
	var p Payment
	var contract, txHash *string
	var reference []byte
	var received *int64
	var confirmations *int
	err := row.Scan(&p.ID, &p.MerchantID, &p.Amount, &p.Currency, &p.Rail, &p.Status, &p.Description,
		&p.PaymentMethod, &p.FailureReason, &p.Fee, &p.RefundedAmount, &p.ExpiresAt, &p.CreatedAt,
		&contract, &reference, &received, &confirmations, &txHash)
	p.Environment = environment(p.Rail)
	if contract != nil {
		p.Crypto = &Crypto{Contract: *contract, Reference: chain.Hex(reference), Received: *received,
			Confirmations: *confirmations, Required: s.Confirmations, TxHash: *txHash}
	}
	return p, err
}

func (s Service) one(ctx context.Context, q store.Querier, clause string, args ...any) (Payment, error) {
	rows, err := q.Query(ctx, selectPayment+clause, args...)
	if err != nil {
		return Payment{}, err
	}
	p, err := pgx.CollectExactlyOneRow(rows, s.scan)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return p, err
}

func (s Service) Get(ctx context.Context, q store.Querier, merchantID, id string) (Payment, error) {
	return s.one(ctx, q, `WHERE p.id = $1 AND p.merchant_id = $2`, id, merchantID)
}

// Lock reads a payment and holds its row until the transaction ends.
func (s Service) Lock(ctx context.Context, tx pgx.Tx, merchantID, id string) (Payment, error) {
	return s.one(ctx, tx, `WHERE p.id = $1 AND p.merchant_id = $2 FOR UPDATE OF p`, id, merchantID)
}

// List returns the newest payments, optionally with one status.
func (s Service) List(ctx context.Context, q store.Querier, merchantID, status string, limit int) ([]Payment, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	rows, err := q.Query(ctx, selectPayment+`WHERE p.merchant_id = $1 AND ($2 = '' OR p.status = $2)
		ORDER BY p.created_at DESC LIMIT $3`, merchantID, status, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, s.scan)
}

func (s Service) Refunds(ctx context.Context, q store.Querier, merchantID, paymentID string) ([]Refund, error) {
	rows, err := q.Query(ctx, `SELECT id, payment_id, amount, reason, 'succeeded', created_at FROM refunds
		WHERE merchant_id = $1 AND payment_id = $2 ORDER BY created_at`, merchantID, paymentID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Refund])
}
