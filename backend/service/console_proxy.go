package service

import (
	"context"
	"log"
	"net/http"
	"time"
)

func (c *console) getUpstreamProxy(w http.ResponseWriter, r *http.Request) {
	v, err := readUpstreamProxy(r.Context(), c.g.store.db, r.PathValue("id"))
	if err != nil {
		c.respond(w, nil, err)
		return
	}
	view, err := v.view()
	c.respond(w, view, err)
}

func (c *console) updateUpstreamProxy(w http.ResponseWriter, r *http.Request) {
	var change struct {
		proxyChange
		Revision *int64 `json:"revision"`
	}
	if decodeJSON(http.MaxBytesReader(w, r.Body, 16<<10), &change) != nil || change.Revision == nil || *change.Revision < 0 {
		apiError(w, 400, "invalid_request", "代理设置格式无效")
		return
	}
	ctx := r.Context()
	id := r.PathValue("id")
	replacement, err := change.replacement()
	if err != nil {
		c.respond(w, nil, err)
		return
	}
	view, err := c.g.store.saveUpstreamProxy(ctx, id, change.Mode, replacement, *change.Revision)
	if err == nil {
		c.audit(ctx, "info", "proxy.updated", "已更新 MCP 代理设置", id, "")
		if err := c.g.recheckProxyAccounts(ctx, id); err != nil {
			log.Printf("schedule proxy readiness check: %v", err)
		}
	}
	c.respond(w, view, err)
}

func (g *gateway) recheckProxyAccounts(ctx context.Context, scope string) error {
	r := g.registry
	if r == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
	defer cancel()
	r.mu.Lock()
	defer r.mu.Unlock()
	// Discard outstanding probes on old routes. The scheduler's normal bounded
	// probe loop checks only affected accounts and respects their maintenance leases.
	rows, err := g.store.db.QueryContext(ctx, `UPDATE account_readiness SET epoch=epoch+1
		WHERE id=? OR (?='' AND id NOT IN (SELECT scope FROM cli_proxy_settings WHERE mode<>'global'))
		RETURNING id`, scope, scope)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		if entry, ok := r.cache[id]; ok {
			entry.next = time.Time{}
			r.cache[id] = entry
		}
	}
	signalScheduler(r.probe)
	return rows.Err()
}
