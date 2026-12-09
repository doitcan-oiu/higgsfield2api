package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

var ErrNoReadyAccounts = errors.New("no ready accounts")

type readinessCache struct {
	info       accountInfo
	billingKey string
	next       time.Time
	holdTrial  bool // Retain billing protection while readiness or credentials are changing.
}

func (e readinessCache) protectsCredits() bool {
	return e.holdTrial || e.info.subscriptionTrial.trialOnly() || ((e.info.hasFreeAllowance() || e.info.MCPTrialOnly || e.info.TrialExpiresAt > 0) && !e.info.canPay())
}

func (r *accountRegistry) setReadiness(id string, entry readinessCache) {
	if r.guarded == nil {
		r.guarded = make(map[string]int)
		for _, e := range r.cache {
			if e.billingKey != "" && e.protectsCredits() {
				r.guarded[e.billingKey]++
			}
		}
	}
	old := r.cache[id]
	if old.billingKey != "" && old.protectsCredits() {
		r.guarded[old.billingKey]--
		if r.guarded[old.billingKey] == 0 {
			delete(r.guarded, old.billingKey)
		}
	}
	if entry.billingKey != "" && entry.protectsCredits() {
		r.guarded[entry.billingKey]++
	}
	r.cache[id] = entry
}

func (r *accountRegistry) removeReadiness(id string) {
	r.setReadiness(id, readinessCache{})
	delete(r.cache, id)
}

func billingIdentity(v accountInfo) string {
	if v.WorkspaceID == "" {
		return ""
	}
	key := strings.ToLower(strings.TrimSpace(v.Email)) + "\x00" + v.WorkspaceID
	return fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
}
func (g *gateway) isManaged(id string) bool {
	r := g.registry
	if r == nil {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.managed[id]
	return ok
}
func (g *gateway) cachedReadiness(id string) accountInfo {
	r := g.registry
	if r != nil {
		r.mu.RLock()
		defer r.mu.RUnlock()
		if r.deleting[id] {
			return accountInfo{Status: "deleting"}
		}
		if entry, ok := r.cache[id]; ok {
			return entry.info
		}
	}
	return accountInfo{Status: "unknown"}
}
func (g *gateway) invalidateReadiness(id string) {
	r := g.registry
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.markUnknown(id, time.Time{})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	// The identity-change transaction also increments the epoch. This fence
	// discards any probe taken before an explicit management refresh.
	_, _ = g.store.db.ExecContext(ctx, "UPDATE account_readiness SET ready=0,epoch=epoch+1 WHERE id=?", id)
	signalScheduler(r.probe)
}

// Caller holds r.mu. Keep an existing credential home visible during an
// account change without attributing its previous email or workspace to it.
func (r *accountRegistry) markUnknown(id string, next time.Time) accountInfo {
	old := r.cache[id]
	info := accountInfo{Status: "unknown", Configured: old.info.Configured}
	r.setReadiness(id, readinessCache{info: info, next: next, billingKey: old.billingKey, holdTrial: old.protectsCredits()})
	return info
}

func (g *gateway) refreshReadiness(ctx context.Context, id string) (accountInfo, error) {
	r := g.registry
	w, ok := g.worker(id)
	if !ok {
		return accountInfo{Status: "unavailable"}, &UpstreamError{Status: 404, Message: "账号不存在或正在删除"}
	}
	if r == nil {
		var info accountInfo
		err := w.call(ctx, "GET", "/internal/account", nil, &info)
		return info, err
	}
	r.mu.Lock()
	guard := r.probes[id]
	if guard == nil {
		guard = &sync.Mutex{}
		r.probes[id] = guard
	}
	r.mu.Unlock()
	guard.Lock()
	defer guard.Unlock()
	if err := ctx.Err(); err != nil {
		return accountInfo{Status: "unavailable"}, err
	}
	var epoch, leaseUntil int64
	if err := g.store.db.QueryRowContext(ctx, `SELECT epoch,COALESCE((SELECT expires_at FROM account_changes WHERE account_id=?),0)
		FROM account_readiness WHERE id=?`, id, id).Scan(&epoch, &leaseUntil); err != nil {
		return accountInfo{Status: "unavailable"}, err
	}
	if time.Until(time.UnixMilli(leaseUntil)) > 0 {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.deleting[id] {
			return accountInfo{Status: "deleting"}, nil
		}
		return r.markUnknown(id, time.UnixMilli(leaseUntil)), nil
	}
	probe, cancel := context.WithTimeout(ctx, 18*time.Second)
	defer cancel()
	var info accountInfo
	upstreamErr := w.call(probe, http.MethodGet, "/internal/account", nil, &info)
	ready := upstreamErr == nil && info.Status == "ready" && identifier.MatchString(info.WorkspaceID)
	if upstreamErr != nil {
		info = accountInfo{Status: "unavailable"}
	} else if info.Status == "ready" && !ready {
		info.Status = "workspace_required"
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	_, managed := r.managed[id]
	_, static := g.workers[id]
	if r.deleting[id] || (!managed && !static) {
		return accountInfo{Status: "deleting"}, nil
	}
	if ready && info.Source != "upstream" {
		notes, err := g.store.trialNotes(ctx, id)
		if err != nil {
			return r.markUnknown(id, time.Now().Add(time.Second)), err
		}
		info.subscriptionTrial = notes.display(id, info)
	}
	// A completed credential change, an in-progress lease or a deletion wins
	// over a probe of the previous identity. Keep the old billing key if its
	// status temporarily cannot be read, so in-flight usage remains attributable.
	result, err := g.store.db.ExecContext(ctx, `UPDATE account_readiness SET ready=?,billing_key=CASE WHEN ? THEN ? ELSE billing_key END
  WHERE id=? AND epoch=? AND NOT EXISTS(SELECT 1 FROM account_changes WHERE account_id=? AND expires_at>?)
  AND NOT EXISTS(SELECT 1 FROM managed_accounts WHERE id=? AND state<>'active')`, ready, ready, billingIdentity(info), id, epoch, id, time.Now().UnixMilli(), id)
	if err != nil {
		return info, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return info, err
	}
	if n == 0 {
		return r.markUnknown(id, time.Now().Add(time.Second)), nil
	}
	if upstreamErr != nil {
		info.Configured = r.cache[id].info.Configured
	}
	ttl := 5 * time.Minute
	if ready {
		ttl = 2 * time.Minute
	} else if upstreamErr != nil {
		ttl = 30 * time.Second
	}
	entry := readinessCache{info: info, billingKey: billingIdentity(info), next: time.Now().Add(ttl)}
	if !ready {
		old := r.cache[id]
		entry.billingKey, entry.holdTrial = old.billingKey, old.protectsCredits()
	}
	r.setReadiness(id, entry)
	return info, upstreamErr
}

// Probe a small oldest-due batch. HTTP creation never waits for a worker probe;
// login and workspace callbacks can refresh one identity immediately.
func (g *gateway) watchReadiness(ctx context.Context) {
	r := g.registry
	if r == nil {
		return
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		type candidate struct {
			id  string
			due time.Time
		}
		r.mu.RLock()
		var due []candidate
		now := time.Now()
		for _, id := range g.accountIDsLocked() {
			next := r.cache[id].next
			if !r.deleting[id] && !next.After(now) {
				due = append(due, candidate{id, next})
			}
		}
		r.mu.RUnlock()
		slices.SortFunc(due, func(a, b candidate) int {
			if n := a.due.Compare(b.due); n != 0 {
				return n
			}
			return strings.Compare(a.id, b.id)
		})
		var wg sync.WaitGroup
		for _, candidate := range due[:min(4, len(due))] {
			wg.Add(1)
			go func(id string) { defer wg.Done(); _, _ = g.refreshReadiness(ctx, id) }(candidate.id)
		}
		wg.Wait()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-r.probe:
		}
	}
}
