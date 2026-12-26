// Package chain reads payments made to the LedgerGatePay contract. It only reads:
// the server never holds a private key.
package chain

import (
	"context"
	"encoding/hex"
)

// Rails backed by a chain.
const (
	RailSim     = "sim_chain" // simulated in the database, no blockchain involved
	RailAnvil   = "anvil"     // local development chain
	RailSepolia = "sepolia"   // public testnet
)

// allowedChainIDs is the complete list of chains this software will talk to. Mainnets are never added.
var allowedChainIDs = map[string]int64{RailAnvil: 31337, RailSepolia: 11155111}

// Payment is one PaymentReceived event.
type Payment struct {
	Amount int64 // gwei
	TxHash string
	Block  uint64
}

type Client interface {
	Head(ctx context.Context) (uint64, error)
	Payments(ctx context.Context, reference [32]byte, from, to uint64) ([]Payment, error)
	// Contract is the address payers send to.
	Contract() string
}

func Hex(b []byte) string { return "0x" + hex.EncodeToString(b) }
