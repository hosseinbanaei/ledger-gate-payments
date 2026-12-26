package chain

import (
	"context"
	"crypto/rand"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Sim is a chain simulation shared by all processes through the database.
// A block is produced every BlockTime.
type Sim struct {
	DB        *pgxpool.Pool
	BlockTime time.Duration
}

func (s Sim) Head(context.Context) (uint64, error) {
	return uint64(time.Now().UnixNano() / int64(s.BlockTime)), nil
}

func (s Sim) Contract() string { return "simulated" }

// Pay records a simulated transaction, included in the next block.
func (s Sim) Pay(ctx context.Context, reference [32]byte, gwei int64) (string, error) {
	head, _ := s.Head(ctx)
	id := make([]byte, 32)
	_, _ = rand.Read(id)
	hash := "sim:" + Hex(id)
	_, err := s.DB.Exec(ctx, `INSERT INTO sim_chain_txs (hash, reference, amount, block) VALUES ($1, $2, $3, $4)`,
		hash, reference[:], gwei, int64(head)+1)
	return hash, err
}

func (s Sim) Payments(ctx context.Context, reference [32]byte, from, to uint64) ([]Payment, error) {
	rows, err := s.DB.Query(ctx, `SELECT amount, hash, block FROM sim_chain_txs
		WHERE reference = $1 AND block BETWEEN $2 AND $3 ORDER BY block`, reference[:], int64(from), int64(to))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Payment])
}
