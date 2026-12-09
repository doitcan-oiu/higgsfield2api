package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"maps"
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
	names     map[string]string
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
		if err == nil && info.MCPUnlimAvailable == nil && v.available == nil && cache.value.available != nil && *cache.value.available {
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
	// Both balance and catalog can report a workspace allowance. A denial
	// from either source still applies, including on a cached catalog hit.
	if v.available != nil && (info.MCPUnlimAvailable == nil || !*v.available) {
		info.MCPUnlimAvailable = v.available
	}
	info.MCPUnlimModels = v.models
	info.MCPUnlimModelNames = v.names
	// The expiry remains useful for display after the allowance is exhausted
	// or has expired; availability controls whether it can still be used.
	if v.expiresAt > 0 && (info.TrialExpiresAt == 0 || v.expiresAt < info.TrialExpiresAt) {
		info.TrialExpiresAt = v.expiresAt
	}
	if info.MCPUnlimAvailable != nil && *info.MCPUnlimAvailable {
		info.MCPTrial = true
	}
	if info.Source == "upstream" && info.Lifecycle == "active" {
		cache.trialOnly = false
	} else if info.MCPTrialOnly || info.MCPTrial || info.TrialExpiresAt > 0 || (v.available != nil && *v.available) {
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
	// The combined tool can also report the selected workspace's allowance.
	tool := catalogListTool(catalog, "models_explore", "models_list")
	if tool == "" {
		// Older MCP servers supply entitlement information only on balance and workspaces.
		return mcpAllowance{}, nil
	}
	video, err := m.mediaAllowance(ctx, tool, "video")
	if err != nil || video.models == nil {
		// Older catalogs report only a workspace-wide flag.
		return video, err
	}
	image, err := m.mediaAllowance(ctx, tool, "image")
	if err != nil {
		return mcpAllowance{}, err
	}
	out := mcpAllowance{models: []string{}, names: map[string]string{}}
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
			maps.Copy(out.names, media.names)
		}
	}
	return out, nil
}

func (m *mcpEngine) mediaAllowance(ctx context.Context, tool, kind string) (mcpAllowance, error) {
	var value mcpAllowance
	seenModels := map[string]bool{}
	for o, err := range m.catalogPages(ctx, tool, kind, true) {
		if err != nil {
			return mcpAllowance{}, err
		}
		if value.models == nil {
			value, err = catalogAllowance(o)
			if err != nil || o["items"] == nil {
				return value, err
			}
			value.models = []string{}
			value.names = map[string]string{}
		}
		rows := o.records("items")
		if rows == nil {
			return mcpAllowance{}, toolFailure(502, "Higgsfield MCP 免费模型目录格式无效。", false)
		}
		for _, row := range rows {
			id := row.text("id")
			if validCatalogModelID(id) && matchesCatalogFilters(row, kind, true) && !seenModels[id] {
				seenModels[id] = true
				value.models = append(value.models, id)
				if name := strings.TrimSpace(row.text("name")); name != "" {
					value.names[id] = name
				}
			}
		}
	}
	return value, nil
}

func catalogAllowance(o toolObject) (mcpAllowance, error) {
	// Only the top-level unlim block describes the caller's allowance.
	// items[].supports_unlim describes the individual model, even for non-trial accounts.
	return parseMCPAllowance(o.object("unlim"))
}

func parseMCPAllowance(u toolObject) (mcpAllowance, error) {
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
