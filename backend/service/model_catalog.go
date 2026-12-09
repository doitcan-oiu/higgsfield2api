package service

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"net/http"
	"slices"
	"sort"
	"sync"
	"time"
)

const (
	maxModelCatalogPages = 32
	// Model contracts contain nested schemas and media descriptions. A complete
	// paginated directory can exceed the ordinary 2 MiB worker response limit.
	maxModelCatalogBytes = 16 << 20
)

func isModelCatalogPath(path string) bool {
	return path == "/internal/models" || path == "/internal/models?unlim=true" || path == "/internal/models?unlim=false"
}

func validCatalogModelID(id string) bool { return validateNativeModel(id) == nil }

func catalogListTool(tools []mcpTool, names ...string) string {
	for _, name := range names {
		if slices.ContainsFunc(tools, func(t mcpTool) bool { return t.Name == name }) {
			return name
		}
	}
	return ""
}

// The query supplies the output type and optional Unlimited filter. Some
// servers repeat those fields on individual rows. Honor explicit exclusions.
func matchesCatalogFilters(row toolObject, kind string, unlimited bool) bool {
	if row["output_type"] != nil && row.text("output_type") != kind {
		return false
	}
	return !unlimited || row["supports_unlim"] == nil || row.flag("supports_unlim")
}

func (m *mcpEngine) catalogPages(ctx context.Context, tool, kind string, unlimited bool) iter.Seq2[toolObject, error] {
	return func(yield func(toolObject, error) bool) {
		params := map[string]any{"type": kind, "limit": 100}
		if tool == "models_explore" {
			params["action"] = "list"
		}
		if unlimited {
			params["unlim"] = true
		}
		seen := map[string]bool{}
		for page := 0; page < maxModelCatalogPages; page++ {
			o, err := m.invoke(ctx, tool, params, false)
			if err != nil {
				yield(nil, err)
				return
			}
			if !yield(o, nil) {
				return
			}
			next := o.text("next_page_token")
			if string(o["has_more"]) == "false" || (next == "" && !o.flag("has_more")) {
				return
			}
			if next == "" || len(next) > 2048 || seen[next] {
				yield(nil, toolFailure(502, "Higgsfield MCP 模型目录分页无效。", false))
				return
			}
			seen[next] = true
			params["after"] = next
		}
		yield(nil, toolFailure(502, "Higgsfield MCP 模型目录分页过多。", false))
	}
}

type modelCatalog struct {
	Models        []map[string]any `json:"models"`
	Source        string           `json:"source"`
	UnlimitedOnly bool             `json:"unlimited_only,omitempty"`
}

// Publish only the model contract. Workspace/account details, checkout links,
// allowance balances and other envelope fields never cross the public API.
func publicModel(row toolObject, kind string) map[string]any {
	id := row.text("id")
	if !validCatalogModelID(id) {
		return nil
	}
	result := map[string]any{"id": id, "object": "model", "created": 0, "owned_by": "higgsfield", "type": kind, "output_type": kind}
	for _, field := range []string{"name", "description", "provider", "provider_name", "api_name", "supports_unlim", "aspect_ratios", "durations", "duration_range", "resolutions", "parameters", "medias"} {
		if raw := row[field]; raw != nil && string(raw) != "null" {
			result[field] = json.RawMessage(raw)
		}
	}
	return result
}

func legacyModelCatalog(unlimited bool) modelCatalog {
	result := modelCatalog{Models: []map[string]any{}, Source: "legacy", UnlimitedOnly: unlimited}
	for id := range durations {
		free := id == "seedance_2_0" || id == "seedance_2_5"
		if unlimited && !free {
			continue
		}
		result.Models = append(result.Models, map[string]any{"id": id, "object": "model", "created": 0, "owned_by": "higgsfield", "type": "video", "output_type": "video", "supports_unlim": free})
	}
	for id := range imageModels {
		result.Models = append(result.Models, map[string]any{"id": id, "object": "model", "created": 0, "owned_by": "higgsfield", "type": "image", "output_type": "image", "supports_unlim": true})
	}
	sort.Slice(result.Models, func(i, j int) bool { return result.Models[i]["id"].(string) < result.Models[j]["id"].(string) })
	return result
}

func (m *mcpEngine) modelCatalog(ctx context.Context, unlimited bool) (modelCatalog, error) {
	tools, err := m.rpc.tools(ctx)
	if err != nil {
		return modelCatalog{}, err
	}
	tool := catalogListTool(tools, "models_explore", "models_list")
	if tool == "" {
		return legacyModelCatalog(unlimited), nil
	}
	result := modelCatalog{Models: []map[string]any{}, Source: "upstream", UnlimitedOnly: unlimited}
	seenModels := map[string]bool{}
	catalogBytes := 128 // Response envelope and delimiters.
	for _, kind := range []string{"video", "image"} {
		for o, err := range m.catalogPages(ctx, tool, kind, unlimited) {
			if err != nil {
				return modelCatalog{}, err
			}
			rows := o.records("items")
			if rows == nil {
				return modelCatalog{}, toolFailure(502, "Higgsfield MCP 模型目录格式无效。", false)
			}
			for _, row := range rows {
				if !matchesCatalogFilters(row, kind, unlimited) {
					continue
				}
				entry := publicModel(row, kind)
				if entry == nil || seenModels[row.text("id")] {
					continue
				}
				if unlimited {
					entry["supports_unlim"] = true
				}
				encoded, err := json.Marshal(entry)
				catalogBytes += len(encoded) + 1
				if err != nil || catalogBytes > maxModelCatalogBytes {
					return modelCatalog{}, toolFailure(502, "Higgsfield MCP 模型目录超过 16 MiB。", false)
				}
				seenModels[row.text("id")] = true
				result.Models = append(result.Models, entry)
			}
		}
	}
	return result, nil
}

// Uncached/static workers cannot inherit the gateway's last account verdict.
// Read the selected workspace without auto-selecting one or changing identity.
func (m *mcpEngine) modelCatalogUnlimited(ctx context.Context) (bool, error) {
	rows, err := m.memberships(ctx)
	if err != nil {
		return false, err
	}
	var selected toolObject
	for _, row := range rows {
		if row.flag("is_selected") {
			if selected != nil {
				return false, toolFailure(502, "MCP 返回了多个当前计费工作区。", false)
			}
			selected = row
		}
	}
	if selected == nil {
		// No choice is made by this read-only endpoint. A later authorization
		// or generation flow can select a workspace through its own controls.
		return true, nil
	}
	info := accountInfo{WorkspaceID: selected.text("id", "workspace_id"), Plan: reportedPlan(selected), subscriptionTrial: reportedSubscriptionTrial(selected)}
	info.MCPTrial, info.TrialExpiresAt = trialDetails(selected)
	info.Name, info.Email = m.auth.profile()
	balance, err := m.invoke(ctx, "balance", map[string]any{}, false)
	if err != nil {
		var upstream *UpstreamError
		if errors.As(err, &upstream) && upstream.Status == 402 {
			return true, nil
		}
		return false, err
	}
	if plan := reportedPlan(balance); plan != "" {
		info.Plan = plan
	}
	if trial := reportedSubscriptionTrial(balance); trial.Source != "" {
		info.subscriptionTrial = trial
	}
	if err := applyBalanceTrial(&info, balance); err != nil {
		return false, err
	}
	if err := m.applyMCPAllowance(ctx, &info); err != nil {
		return false, err
	}
	return !info.canPay(), nil
}

func (g *gateway) models(w http.ResponseWriter, r *http.Request, p project) {
	accounts, err := g.poolAccounts(r.Context(), p)
	if err != nil {
		internalError(w, err)
		return
	}
	if len(accounts) == 0 {
		// Keep the pre-discovery endpoint useful for initial setup and old
		// deployments; these are documented compatibility models, not a grant.
		writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": legacyModelCatalog(false).Models, "catalog_source": "legacy"})
		return
	}
	accounts = slices.Clone(accounts)
	sort.Strings(accounts)
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	type outcome struct {
		catalog   modelCatalog
		err       error
		unlimited bool
	}
	results := make([]outcome, len(accounts))
	var wait sync.WaitGroup
	limit := make(chan struct{}, 4)
	for index, id := range accounts {
		wait.Add(1)
		go func() {
			defer wait.Done()
			select {
			case limit <- struct{}{}:
				defer func() { <-limit }()
			case <-ctx.Done():
				results[index].err = ctx.Err()
				return
			}
			worker, ok := g.worker(id)
			if !ok {
				results[index].err = toolFailure(503, "模型目录对应账号已不可用。", false)
				return
			}
			info := g.cachedReadiness(id)
			unlimited := info.Status == "ready" && !info.canPay()
			path := "/internal/models"
			if unlimited {
				path += "?unlim=true"
			} else if info.Status == "ready" && info.canPay() {
				path += "?unlim=false"
			}
			var catalog modelCatalog
			err := worker.call(ctx, http.MethodGet, path, nil, &catalog)
			var upstream *UpstreamError
			if errors.As(err, &upstream) && (upstream.Status == 404 || upstream.Status == 405 || upstream.Status == 501) {
				catalog, err = legacyModelCatalog(unlimited), nil
			}
			results[index] = outcome{catalog: catalog, err: err, unlimited: unlimited || catalog.UnlimitedOnly}
		}()
	}
	wait.Wait()
	models := map[string]map[string]any{}
	succeeded, live := false, false
	for _, result := range results {
		if result.err != nil {
			continue
		}
		succeeded = true
		live = live || result.catalog.Source == "upstream"
		for _, entry := range result.catalog.Models {
			// Validate the worker contract again; never relay arbitrary worker
			// metadata or expose a different project's account identifiers.
			raw, _ := json.Marshal(entry)
			var object toolObject
			if json.Unmarshal(raw, &object) != nil {
				continue
			}
			if result.unlimited && !object.flag("supports_unlim") {
				continue
			}
			kind := object.text("type", "output_type")
			if kind != "video" && kind != "image" {
				continue
			}
			clean := publicModel(object, kind)
			if clean == nil {
				continue
			}
			id := object.text("id")
			if old, exists := models[id]; !exists {
				models[id] = clean
			} else {
				// A legacy worker can appear before a current worker in the
				// deterministic account order. Preserve the richer live contract.
				for field, value := range clean {
					if _, present := old[field]; !present {
						old[field] = value
					}
				}
				if object.flag("supports_unlim") {
					old["supports_unlim"] = true
				}
			}
		}
	}
	if !succeeded {
		apiError(w, http.StatusBadGateway, "model_catalog_unavailable", "无法读取当前项目账号的模型目录，请稍后重试。")
		return
	}
	ids := make([]string, 0, len(models))
	for id := range models {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	data := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		data = append(data, models[id])
	}
	source := "legacy"
	if live {
		source = "upstream"
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data, "catalog_source": source})
}
