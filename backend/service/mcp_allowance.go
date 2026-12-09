package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"time"
)

// Each worker has its own cache. A new login, proxy, selected workspace or
// plan starts a distinct lookup. No credential or proxy URL is retained.
type mcpAllowanceScope struct {
	workspace, email, plan string
	identity               uint64
	route                  [32]byte
}

type mcpAllowance struct {
	available *bool
	expiresAt int64
	models    []string
}

type mcpAllowanceCache struct {
	mu        sync.Mutex
	scope     mcpAllowanceScope
	until     time.Time
	value     mcpAllowance
	err       error
	trialOnly bool
}

func (m *mcpEngine) applyMCPAllowance(ctx context.Context, info *accountInfo) error {
	proxy, _ := ctx.Value(upstreamProxyKey{}).(string)
	key := mcpAllowanceScope{workspace: info.WorkspaceID, email: info.Email, plan: info.Plan,
		identity: m.auth.identity.Load(), route: sha256.Sum256([]byte(proxy))}
	cache := &m.allowance
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.scope != key {
		if cache.scope.workspace != key.workspace || cache.scope.email != key.email || cache.scope.identity != key.identity {
			cache.trialOnly = false
		}
		cache.scope, cache.until, cache.value, cache.err = key, time.Time{}, mcpAllowance{}, nil
	}
	if !time.Now().Before(cache.until) {
		v, err := m.readMCPAllowance(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil && v.available == nil && cache.value.available != nil && *cache.value.available {
			// A previously confirmed source disappearing is not a transition
			// to a credit-funded subscription.
			err = toolFailure(503, "Higgsfield 暂未确认当前工作区的 MCP 免费生成额度，请稍后重试。", false)
		}
		cache.err = err
		if err != nil {
			cache.until = time.Now().Add(5 * time.Second)
		} else {
			cache.value = v
			cache.until = time.Now().Add(time.Minute)
			if v.available != nil && *v.available && v.expiresAt > 0 {
				if end := time.Unix(v.expiresAt, 0); end.Before(cache.until) {
					cache.until = end
				}
			}
		}
	}
	if cache.err != nil {
		return cache.err
	}
	v := cache.value
	info.MCPUnlimAvailable = v.available
	info.MCPUnlimModels = v.models
	// The expiry remains useful for display after the allowance is exhausted
	// or has expired; availability controls whether it can still be used.
	if v.expiresAt > 0 {
		info.TrialExpiresAt = v.expiresAt
	}
	if v.available != nil && *v.available {
		info.MCPTrial = true
	}
	if info.Source == "upstream" && info.Lifecycle == "active" {
		cache.trialOnly = false
	} else if info.MCPTrial || info.TrialExpiresAt > 0 {
		cache.trialOnly = true
	}
	info.MCPTrialOnly = cache.trialOnly
	return nil
}

func (m *mcpEngine) readMCPAllowance(ctx context.Context) (mcpAllowance, error) {
	catalog, err := m.rpc.tools(ctx)
	if err != nil {
		return mcpAllowance{}, err
	}
	if !slices.ContainsFunc(catalog, func(tool mcpTool) bool { return tool.Name == "models_explore" }) {
		// Older MCP servers supply entitlement information only on balance and workspaces.
		return mcpAllowance{}, nil
	}
	video, err := m.mediaAllowance(ctx, "video")
	if err != nil || video.models == nil {
		// Older catalogs report only a workspace-wide flag.
		return video, err
	}
	image, err := m.mediaAllowance(ctx, "image")
	if err != nil {
		return mcpAllowance{}, err
	}
	out := mcpAllowance{models: []string{}}
	for _, media := range []mcpAllowance{video, image} {
		if media.available != nil && *media.available {
			out.available = media.available
			if media.expiresAt > 0 && (out.expiresAt == 0 || media.expiresAt < out.expiresAt) {
				out.expiresAt = media.expiresAt
			}
		}
	}
	if out.available == nil && video.available != nil && image.available != nil {
		out.available = video.available // Both media catalogs explicitly reported false.
	}
	if out.available != nil && !*out.available {
		// Preserve the reported end date even when neither catalog is usable.
		// An unavailable media catalog must not shorten an available one's term.
		for _, media := range []mcpAllowance{video, image} {
			if media.expiresAt > 0 && (out.expiresAt == 0 || media.expiresAt < out.expiresAt) {
				out.expiresAt = media.expiresAt
			}
		}
	}
	for _, media := range []mcpAllowance{video, image} {
		if (media.available == nil && out.available == nil) || (media.available != nil && *media.available) {
			out.models = append(out.models, media.models...)
		}
	}
	return out, nil
}

func (m *mcpEngine) mediaAllowance(ctx context.Context, kind string) (mcpAllowance, error) {
	params := map[string]any{"action": "list", "type": kind, "unlim": true, "limit": 100}
	var value mcpAllowance
	seen := map[string]bool{}
	seenModels := map[string]bool{}
	for page := 0; page < maxModelCatalogPages; page++ {
		o, err := m.invoke(ctx, "models_explore", params, false)
		if err != nil {
			return mcpAllowance{}, err
		}
		if len(seen) == 0 {
			value, err = catalogAllowance(o)
			if err != nil || o["items"] == nil {
				return value, err
			}
			value.models = []string{}
		}
		rows := o.records("items")
		if rows == nil {
			return mcpAllowance{}, toolFailure(502, "Higgsfield MCP 免费模型目录格式无效。", false)
		}
		for _, row := range rows {
			id := row.text("id")
			if validCatalogModelID(id) && row.flag("supports_unlim") && !seenModels[id] {
				seenModels[id] = true
				value.models = append(value.models, id)
			}
		}
		if !o.flag("has_more") {
			return value, nil
		}
		next := o.text("next_page_token")
		if next == "" || len(next) > 2048 || seen[next] {
			return mcpAllowance{}, toolFailure(502, "Higgsfield MCP 免费模型目录分页无效。", false)
		}
		seen[next] = true
		params["after"] = next
	}
	return mcpAllowance{}, toolFailure(502, "Higgsfield MCP 免费模型目录分页过多。", false)
}

func catalogAllowance(o toolObject) (mcpAllowance, error) {
	// Only the top-level unlim block describes the caller's allowance.
	// items[].supports_unlim describes the individual model, even for non-trial accounts.
	u := o.object("unlim")
	if u == nil || u["available"] == nil || string(u["available"]) == "null" {
		return mcpAllowance{}, nil
	}
	var available bool
	if json.Unmarshal(u["available"], &available) != nil {
		return mcpAllowance{}, toolFailure(502, "Higgsfield MCP 免费生成额度格式无效。", false)
	}
	var end int64
	if raw := u["expires_at"]; raw != nil && string(raw) != "null" {
		var stamp string
		valid := false
		if json.Unmarshal(raw, &end) == nil && end > 0 {
			valid = true
			if end >= 1e12 {
				end /= 1000
			}
		} else if json.Unmarshal(raw, &stamp) == nil {
			dt, err := time.Parse(time.RFC3339, strings.TrimSpace(stamp))
			if err == nil {
				end, valid = dt.Unix(), true
			}
		}
		if !valid {
			if available {
				return mcpAllowance{}, toolFailure(502, "Higgsfield MCP 免费生成额度到期时间无效。", false)
			}
			// Older servers may use empty or invalid date placeholders when
			// no allowance is available. Display metadata must not break login.
			end = 0
		}
	}
	if raw := u["remaining"]; raw != nil && string(raw) != "null" {
		n := u.number("remaining")
		if n == nil || *n < 1 {
			available = false
		}
	}
	if end > 0 && end <= time.Now().Unix() {
		available = false
	}
	return mcpAllowance{available: &available, expiresAt: end}, nil
}

func (c *mcpAllowanceCache) expirePositive() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.value.available != nil && *c.value.available {
		c.until = time.Time{}
	}
}
