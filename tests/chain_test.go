package tests

import (
	"context"
	"testing"

	"ledgergate/internal/chain"
	"ledgergate/internal/ledger"
	"ledgergate/internal/payment"
)

// fakeChain lets a test move the head and remove transactions, as a reorganisation does.
type fakeChain struct {
	head uint64
	logs []chain.Payment
}

func (f *fakeChain) Head(context.Context) (uint64, error) { return f.head, nil }
func (f *fakeChain) Contract() string                     { return "0xfake" }
func (f *fakeChain) Payments(context.Context, [32]byte, uint64, uint64) ([]chain.Payment, error) {
	return f.logs, nil
}

func TestChainPaymentConfirmsAndReversesAfterReorg(t *testing.T) {
	h := newHarness(t)
	node := &fakeChain{head: 100}
	h.api.Payments.Chains[chain.RailAnvil] = node
	var p payment.Payment
	h.call("POST", "/v1/payments", h.key, "c", `{"amount":1000,"currency":"ETH","rail":"anvil"}`, &p)

	step := func(want string) {
		t.Helper()
		if err := h.api.Payments.WatchChains(context.Background(), h.api.DB); err != nil {
			t.Fatal(err)
		}
		if got := h.get(p.ID).Status; got != want {
			t.Fatalf("head %d: status %q, want %q", node.head, got, want)
		}
	}
	step(payment.RequiresConfirmation)

	node.head, node.logs = 101, []chain.Payment{{Amount: 1200, TxHash: "0x1", Block: 101}}
	step(payment.Pending)
	node.head = 103
	step(payment.Succeeded)
	step(payment.Succeeded) // observing again must not post twice
	if h.balance(ledger.Clearing) != 1200 || h.balance(ledger.Unallocated) != 200 || h.balance(ledger.Payable) != 975 {
		t.Fatal("unexpected balances after capture")
	}

	node.logs, node.head = nil, 102 // a lagging node is not a reorganisation
	step(payment.Succeeded)
	node.head = 105
	step(payment.Reversed)
	for _, account := range []string{ledger.Clearing, ledger.Unallocated, ledger.Payable, ledger.FeeRevenue} {
		if h.balance(account) != 0 {
			t.Errorf("%s is not zero after reversal", account)
		}
	}
	if n := h.count(`SELECT count(*) FROM journal_entries`); n != 2 {
		t.Errorf("%d entries, want the original and its reversal", n)
	}
}
