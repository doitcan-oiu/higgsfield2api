package service

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"math"
	"time"
)

func validPayment(amount *float64) *float64 {
	if amount == nil || *amount < 0 || math.IsNaN(*amount) || math.IsInf(*amount, 0) {
		return nil
	}
	return amount
}

// Each lookup is a read of the original upstream job. Only its payment field
// is backfilled. Historical results and lifecycle events must remain intact.
func (g *gateway) backfillOnePayment(ctx context.Context) error {
	now := time.Now()
	var id, account, upstream string
	err := g.store.db.QueryRowContext(ctx, `UPDATE jobs SET credits_check_after=? WHERE id=(
		SELECT id FROM jobs WHERE credits_used IS NULL AND upstream_id<>'' AND status IN ('completed','failed')
			AND credits_check_after<=?
			AND NOT EXISTS (SELECT 1 FROM managed_accounts a WHERE a.id=jobs.account_id AND a.state<>'active')
			AND NOT EXISTS (SELECT 1 FROM account_cooldowns c WHERE c.account_id=jobs.account_id AND c.until_ms>?)
		ORDER BY credits_check_after, created_at DESC, id LIMIT 1)
		RETURNING id,account_id,upstream_id`,
		now.Add(10*time.Minute).Unix(), now.Unix(), now.UnixMilli()).Scan(&id, &account, &upstream)
	if err != nil {
		return err
	}
	worker, ok := g.worker(account)
	if !ok {
		return nil
	}
	state, err := worker.status(ctx, upstream)
	if err != nil {
		var failure *UpstreamError
		if errors.As(err, &failure) && failure.Status == 429 {
			return g.store.coolAccount(ctx, account)
		}
		return nil // Retry after the persisted delay, including after a restart.
	}
	if state.Status != "completed" && state.Status != "failed" {
		return nil
	}
	_, err = g.store.db.ExecContext(ctx, `UPDATE jobs SET credits_used=?, credits_check_after=?
		WHERE id=? AND account_id=? AND upstream_id=? AND credits_used IS NULL`,
		validPayment(state.CreditsUsed), now.Add(24*time.Hour).Unix(), id, account, upstream)
	return err
}

func (g *gateway) backfillPayments(ctx context.Context) {
	for ctx.Err() == nil {
		request, cancel := context.WithTimeout(ctx, 20*time.Second)
		err := g.backfillOnePayment(request)
		cancel()
		wait := 5 * time.Second
		if errors.Is(err, sql.ErrNoRows) {
			wait = time.Minute
		} else if err != nil && ctx.Err() == nil {
			log.Printf("backfill job payment: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}
