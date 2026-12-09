package service

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"
)

// Registration and deletion serialize rare lifecycle operations. The DB
// tombstone permanently reserves the name, including after a gateway restart.
func (g *gateway) deleteAccount(ctx context.Context, id string) error {
	return g.removeManagedAccount(ctx, id, false)
}

// Explicit deletion cancels credential changes, while unattended cleanup must
// leave their leases alone. Both paths still protect every active generation.
func (g *gateway) removeManagedAccount(ctx context.Context, id string, cancelChanges bool) error {
	if _, static := g.workers[id]; static {
		return &UpstreamError{Status: 409, Message: "配置文件中的固定账号不能在网页删除"}
	}
	r := g.registry
	if !identifier.MatchString(id) || r == nil || r.base == "" {
		return &UpstreamError{Status: 404, Message: "未找到此动态账号"}
	}
	r.lifecycle.Lock()
	defer r.lifecycle.Unlock()
	tx, err := g.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var state string
	err = tx.QueryRowContext(ctx, "SELECT state FROM managed_accounts WHERE id=?", id).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return &UpstreamError{Status: 404, Message: "未找到此动态账号"}
	}
	if err != nil {
		return err
	}
	if state == "deleted" {
		return nil
	}
	var busy bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM account_load WHERE account_id=? AND active>0)
   OR (?=0 AND EXISTS(SELECT 1 FROM account_changes WHERE account_id=? AND expires_at>?))`, id, cancelChanges, id, time.Now().UnixMilli()).Scan(&busy); err != nil {
		return err
	}
	if busy {
		return ErrAccountBusy
	}
	if _, err := tx.ExecContext(ctx, "UPDATE managed_accounts SET state='deleting' WHERE id=?", id); err != nil {
		return err
	}
	if cancelChanges {
		// Fence new changes before removing the old lease, under the same write
		// lock used by BeginAccountChange and generation reservations.
		if _, err := tx.ExecContext(ctx, "DELETE FROM account_changes WHERE account_id=?", id); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE account_readiness SET ready=0,epoch=epoch+1 WHERE id=?", id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	r.mu.Lock()
	r.deleting[id] = true
	r.removeReadiness(id)
	r.mu.Unlock()
	signalScheduler(g.store.policyChanged)
	callCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	// An interrupted deletion stays unrouteable. Repeating DELETE is safe even
	// if the pool already erased the credential home before losing its response.
	// The pool stops the worker before erasing its home, canceling any ongoing
	// OAuth or workspace request without waiting for its former lease to expire.
	if err := r.remoteFor(id).call(callCtx, http.MethodDelete, "", nil, &struct{}{}); err != nil {
		return err
	}
	finish, err := g.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer finish.Rollback()
	if _, err = finish.ExecContext(ctx, "UPDATE managed_accounts SET state='deleted' WHERE id=?", id); err != nil {
		return err
	}
	for _, q := range []string{
		"DELETE FROM account_readiness WHERE id=?", "DELETE FROM account_changes WHERE account_id=?",
		"DELETE FROM account_cooldowns WHERE account_id=?", "DELETE FROM account_load WHERE account_id=? AND active=0",
		"DELETE FROM cli_proxy_settings WHERE scope=?",
		"DELETE FROM subscription_trial_notes WHERE account_id=?",
	} {
		if _, err := finish.ExecContext(ctx, q, id); err != nil {
			return err
		}
	}
	if err = finish.Commit(); err != nil {
		return err
	}
	r.mu.Lock()
	delete(r.managed, id)
	delete(r.deleting, id)
	r.removeReadiness(id)
	delete(r.probes, id)
	r.mu.Unlock()
	signalScheduler(g.store.policyChanged)
	return nil
}

func (g *gateway) resumeDeletions(ctx context.Context) {
	r := g.registry
	if r == nil || r.base == "" {
		return
	}
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for ctx.Err() == nil {
		r.mu.RLock()
		var ids []string
		for id, deleting := range r.deleting {
			if deleting {
				ids = append(ids, id)
			}
		}
		r.mu.RUnlock()
		for _, id := range ids {
			if ctx.Err() != nil {
				return
			}
			_ = g.deleteAccount(ctx, id)
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}
