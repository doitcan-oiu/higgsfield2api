package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

var errAccountExists = errors.New("account ID already exists")

// Static workers keep their own credentials. Only accounts registered by an
// administrator use the fixed pool origin and the separate private pool token.
type accountRegistry struct {
	base      string
	token     string
	client    *http.Client
	mu        sync.RWMutex
	managed   map[string]remote
	deleting  map[string]bool
	lifecycle sync.Mutex
	cache     map[string]readinessCache
	guarded   map[string]int // Billing identities with at least one free-only credential.
	probes    map[string]*sync.Mutex
	probe     chan struct{}
}

func (g *gateway) initRegistry(ctx context.Context, origin, token string) error {
	states, err := g.store.managedStates(ctx)
	if err != nil {
		return err
	}
	configured := origin != "" || token != ""
	if !configured {
		if p, ok := g.poolProject(); ok && len(p.Accounts) == 0 {
			return errors.New("configure H2_POOL_URL and H2_POOL_TOKEN for a pool without static accounts")
		}
		for _, state := range states {
			if state != "deleted" {
				return errors.New("configure H2_POOL_URL and H2_POOL_TOKEN for existing managed accounts")
			}
		}
	}
	base := ""
	if configured {
		u, err := url.Parse(origin)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
			return errors.New("configure H2_POOL_URL as a worker origin without a path or userinfo")
		}
		if len(token) < 24 || strings.ContainsAny(token, " \t\r\n") {
			return errors.New("set H2_POOL_TOKEN to a dedicated private token")
		}
		base = u.Scheme + "://" + u.Host
	}
	if _, reused := g.projects[sha256.Sum256([]byte(token))]; reused {
		return errors.New("pool and project keys must be distinct")
	}
	for _, w := range g.workers {
		if configured && w.token == token {
			return errors.New("pool and static worker keys must be distinct")
		}
	}
	r := &accountRegistry{base: base, token: token, client: workerClient(), managed: map[string]remote{}, deleting: map[string]bool{}, cache: map[string]readinessCache{}, probes: map[string]*sync.Mutex{}, probe: make(chan struct{}, 1)}
	for id, state := range states {
		if _, ok := g.workers[id]; ok || !identifier.MatchString(id) {
			return fmt.Errorf("managed account %q conflicts with static configuration or has an invalid ID", id)
		}
		if state != "deleted" {
			r.managed[id] = r.remoteFor(id)
			r.deleting[id] = state == "deleting"
		}
	}
	g.registry = r
	tx, err := g.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range g.accountIDs() {
		var entry readinessCache
		if err = tx.QueryRowContext(ctx, `INSERT INTO account_readiness(id) VALUES(?) ON CONFLICT(id) DO UPDATE SET ready=0,epoch=epoch+1
			RETURNING billing_key, EXISTS(SELECT 1 FROM subscription_trial_notes WHERE account_id=?)`, id, id).Scan(&entry.billingKey, &entry.holdTrial); err != nil {
			return err
		}
		if entry.billingKey != "" || entry.holdTrial {
			entry.info.Status = "unknown"
			r.setReadiness(id, entry)
		}
	}
	return tx.Commit()
}

func (r *accountRegistry) remoteFor(id string) remote {
	return remote{address: r.base + "/accounts/" + id, token: r.token, account: id, client: r.client}
}

func (g *gateway) worker(id string) (remote, bool) {
	w, ok := g.workers[id]
	if !ok && g.registry != nil {
		r := g.registry
		r.mu.RLock()
		w, ok = r.managed[id]
		ok = ok && !r.deleting[id]
		r.mu.RUnlock()
	}
	if ok && g.store != nil {
		w.proxyFor = g.store.effectiveUpstreamProxy
	}
	return w, ok
}

func (g *gateway) accountIDs() []string {
	if g.registry != nil {
		g.registry.mu.RLock()
		defer g.registry.mu.RUnlock()
	}
	return g.accountIDsLocked()
}

func (g *gateway) accountIDsLocked() []string {
	ids := make([]string, 0, len(g.workers))
	if g.registry != nil {
		for id := range g.registry.managed {
			ids = append(ids, id)
		}
	}
	for id := range g.workers {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func (g *gateway) poolAccounts(ctx context.Context, p project) ([]string, error) {
	if p.ID != "pool" || g.registry == nil {
		return p.Accounts, nil
	}
	r := g.registry
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.poolAccountsLocked(p), nil
}

func (r *accountRegistry) poolAccountsLocked(p project) []string {
	var ids []string
	for _, id := range p.Accounts {
		e := r.cache[id]
		if !r.deleting[id] && (e.info.Status == "ready" || (p.ID != "pool" && e.legacyPinned())) {
			ids = append(ids, id)
		}
	}
	var managed []string
	if p.ID == "pool" {
		for id := range r.managed {
			if !r.deleting[id] && r.cache[id].info.Status == "ready" {
				managed = append(managed, id)
			}
		}
	}
	slices.Sort(managed)
	seen := map[string]bool{}
	var unique []string
	for _, id := range append(ids, managed...) {
		e := r.cache[id]
		key := e.billingKey
		if key != "" && (seen[key] || (r.guarded[key] > 0 && !e.protectsCredits())) {
			continue
		}
		seen[key] = true
		unique = append(unique, id)
	}
	return unique
}

func (e readinessCache) legacyPinned() bool {
	return (e.info.Status == "" || e.info.Status == "unavailable") && e.billingKey == "" && !e.protectsCredits()
}

// A configured project is pinned to its listed workers. Only the shared pool
// automatically adds and prioritizes the workspaces discovered by the registry.
func (g *gateway) generationAccounts(p project, in input) accountTiers {
	compatible := mcpTrialVideoRequest(in.Model, in.Size, in.Seconds, len(in.Reference) > 0, in.Params, in.Medias, in.DraftJobID)
	return g.eligibleAccounts(p, in.Model, compatible, in.UnlimitedOnly)
}

// Native requests may use model capabilities newer than our compatibility
// defaults. A confirmed trial still sends use_unlim=true; a known model
// catalog remains authoritative in trialSupports before dispatch and billing.
func mcpTrialVideoRequest(model, size, seconds string, hasReference bool, params map[string]any, medias []VideoMedia, draft string) bool {
	if len(params) > 0 || len(medias) > 0 || draft != "" || (len(durations[model]) == 0 && model != retiredVideoModel) {
		return true
	}
	return mcpTrialVideo(model, size, seconds, hasReference)
}

func (i accountInfo) hasFreeAllowance() bool {
	return i.MCPTrial || (i.MCPUnlimAvailable != nil && *i.MCPUnlimAvailable)
}

func (i accountInfo) trialSupports(model string) bool {
	return (i.MCPUnlimAvailable == nil || *i.MCPUnlimAvailable) &&
		(i.TrialExpiresAt == 0 || i.TrialExpiresAt > time.Now().Unix()) &&
		(!i.subscriptionTrial.trialOnly() || i.subscriptionTrial.current().Active) &&
		(i.MCPUnlimModels == nil || slices.Contains(i.MCPUnlimModels, model))
}

func (i accountInfo) canPay() bool {
	if !isMCPPaidPlan(i.Plan) || i.subscriptionTrial.trialOnly() || (i.Lifecycle != "" && i.Lifecycle != "active") {
		return false
	}
	// An identified paid subscription may also have a free model allowance.
	// On older servers MCPTrial alone only establishes the free entitlement.
	return (!i.hasFreeAllowance() && !i.MCPTrialOnly && i.TrialExpiresAt == 0) || (i.Source == "upstream" && i.Lifecycle == "active")
}

func (g *gateway) eligibleAccounts(p project, model string, compatible, strict bool) accountTiers {
	if g.registry == nil {
		if strict {
			tiers := accountTiers{ready: len(p.Accounts) > 0}
			// Explicit Unlimited requests always keep use_unlim=true. Let the
			// provider decide support for new models and parameter combinations.
			tiers.trial = p.Accounts
			return tiers
		}
		return accountTiers{regular: p.Accounts}
	}
	r := g.registry
	r.mu.RLock()
	defer r.mu.RUnlock()
	ready := r.poolAccountsLocked(p)
	tiers := accountTiers{ready: len(ready) > 0, trialExpiry: make(map[string]int64), workspace: make(map[string]string),
		trialPlan: make(map[string]string), paidNoteBindings: make(map[string]trialBinding)}
	for _, id := range ready {
		entry := r.cache[id]
		info := entry.info
		tiers.workspace[id] = info.WorkspaceID
		if p.ID != "pool" && entry.legacyPinned() {
			if !strict {
				tiers.regular = append(tiers.regular, id)
				tiers.paidNoteBindings[id] = trialBinding{account: id}
			} else {
				tiers.trial = append(tiers.trial, id)
			}
			continue
		}
		if strict {
			// Send use_unlim=true in both tiers. Prefer known allowance holders;
			// the provider can also accept or reject an opt-in on any ready workspace.
			if info.MCPUnlimAvailable != nil && *info.MCPUnlimAvailable && info.trialSupports(model) {
				tiers.trial = append(tiers.trial, id)
			} else {
				tiers.regular = append(tiers.regular, id)
			}
			continue
		}
		if (compatible || info.MCPUnlimModels != nil) && (info.hasFreeAllowance() || info.subscriptionTrial.trialOnly()) && info.trialSupports(model) {
			tiers.trial = append(tiers.trial, id)
			expiry := info.TrialExpiresAt
			if info.subscriptionTrial.current().Active {
				tiers.trialPlan[id] = strings.ToLower(strings.TrimSpace(info.Plan))
				if at := info.subscriptionTrial.ExpiresAt; at > 0 && (expiry == 0 || at < expiry) {
					expiry = at
				}
			}
			tiers.trialExpiry[id] = expiry
			continue
		}
		if info.canPay() && (info.Credits == nil || *info.Credits > 0) {
			tiers.regular = append(tiers.regular, id)
			if info.Source != "upstream" {
				tiers.paidNoteBindings[id] = trialBinding{id, info.WorkspaceID, strings.ToLower(strings.TrimSpace(info.Plan))}
			}
		}
	}
	return tiers
}
func (s *Store) managedStates(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id,state FROM managed_accounts")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	states := map[string]string{}
	for rows.Next() {
		var id, state string
		if err = rows.Scan(&id, &state); err != nil {
			return nil, err
		}
		states[id] = state
	}
	return states, rows.Err()
}
func (g *gateway) register(ctx context.Context, id string) error {
	return g.registerOnboarding(ctx, id, 0, initialUpstreamProxy{Mode: "global"})
}
func (g *gateway) registerOnboarding(ctx context.Context, id string, expiresAt int64, proxy initialUpstreamProxy) error {
	if !identifier.MatchString(id) {
		return &UpstreamError{Status: 400, Message: "账号 ID 须为 1–64 位英文字母、数字、下划线或短横线，并以字母或数字开头"}
	}
	if _, ok := g.worker(id); ok {
		return errAccountExists
	}
	r := g.registry
	if r == nil || r.base == "" {
		return &UpstreamError{Status: 503, Message: "请为网关配置 H2_POOL_URL 和 H2_POOL_TOKEN"}
	}
	if _, ok := g.poolProject(); !ok {
		return missingPoolProject()
	}
	r.lifecycle.Lock()
	defer r.lifecycle.Unlock()
	var exists bool
	if err := g.store.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM managed_accounts WHERE id=?)", id).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return errAccountExists
	}
	w := r.remoteFor(id)
	var acknowledgement struct{}
	if err := w.call(ctx, http.MethodPut, "", nil, &acknowledgement); err != nil {
		return err
	}

	// Provisioning is idempotent. Publish the worker locally only after the
	// account, readiness and any requested login marker have committed.
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.managed[id]; ok {
		return errAccountExists
	}
	tx, err := g.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "INSERT INTO managed_accounts(id,created_at) VALUES(?,?) ON CONFLICT DO NOTHING", id, time.Now().Unix())
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return errAccountExists
	}
	if expiresAt > 0 {
		if _, err = tx.ExecContext(ctx, "INSERT INTO onboarding_accounts(id,expires_at) VALUES(?,?)", id, expiresAt); err != nil {
			return err
		}
	}
	if proxy.Mode != "global" {
		if err := setUpstreamProxy(ctx, tx, id, proxy.Mode, proxy.URL); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO account_readiness(id) VALUES(?)", id); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	r.managed[id] = w
	signalScheduler(g.store.policyChanged)
	return nil
}

func (c *console) saveSettings(ctx context.Context, p SchedulingPolicy) (SchedulingPolicy, error) {
	return c.g.store.SavePolicy(ctx, p, c.g.accountIDs())
}

type accountNotReady struct{ id string }

func (g *gateway) poolProject() (project, bool) {
	for _, p := range g.projects {
		if p.ID == "pool" {
			return p, true
		}
	}
	return project{}, false
}

func missingPoolProject() error {
	return &UpstreamError{Status: 409, Message: "请先在网关配置中添加 ID 为 pool 的项目并绑定其 API 密钥"}
}

func (e *accountNotReady) Error() string {
	return "账号 " + e.id + " 需先完成登录并选择有效的计费工作区"
}
