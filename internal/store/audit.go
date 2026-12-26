package store

import "context"

// Audit appends a security-relevant action to the audit log.
func Audit(ctx context.Context, q Querier, merchantID, actor, action, target string) error {
	_, err := q.Exec(ctx, `INSERT INTO audit_log (merchant_id, actor, action, target) VALUES ($1, $2, $3, $4)`,
		merchantID, actor, action, target)
	return err
}
