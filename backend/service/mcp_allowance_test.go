package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"
)

func TestMCPAllowanceIsCallerScopedAndCached(t *testing.T) {
	e, f := mcpFixture(t, "Ultra", "object")
	f.catalog = append(f.catalog, mcpTool{Name: "models_explore", InputSchema: json.RawMessage(`{"type":"object"}`)})
	f.answers["models_explore"] = []string{
		`{"unlim":{"available":false,"remaining":null,"expires_at":null}}`,
		`{"unlim":{"available":true,"remaining":1,"expires_at":"2099-01-01T00:00:00Z"}}`,
		`{"unlim":null}`,
		`{"unlim":{"available":false}}`,
		`{"unlim":{"available":true,"remaining":0}}`,
		`{"unlim":{"available":true,"expires_at":946684800}}`,
	}
	calls := 0
	f.onCall = func(name string, args map[string]any) {
		if name == "models_explore" {
			calls++
			if args["action"] != "list" || args["unlim"] != true || args["type"] != "video" || args["limit"] != 100 {
				t.Fatal(args)
			}
		}
	}
	info := accountInfo{Status: "ready", WorkspaceID: "first", Plan: "Ultra"}
	ctx := context.Background()
	check := func(want bool) {
		t.Helper()
		curr := info
		if err := e.applyMCPAllowance(ctx, &curr); err != nil || curr.MCPUnlimAvailable == nil || *curr.MCPUnlimAvailable != want || curr.MCPTrial != want || curr.Source != "" {
			t.Fatal(curr, err)
		}
	}
	check(false)
	check(false)
	if calls != 1 {
		t.Fatal("uncached negative")
	}
	info.WorkspaceID = "second"
	check(true)
	check(true)
	if calls != 2 {
		t.Fatal("stale workspace cache or uncached positive")
	}
	e.allowance.expirePositive()
	err := e.applyMCPAllowance(ctx, &info)
	var up *UpstreamError
	if !errors.As(err, &up) || up.Status != 503 {
		t.Fatal("silently changed billing after the allowance disappeared", err)
	}
	ctx = context.WithValue(ctx, upstreamProxyKey{}, "http://proxy.example")
	check(false)
	e.auth.identity.Add(1)
	check(false)
	info.WorkspaceID = "third"
	check(false)
	if calls != 6 {
		t.Fatal("scope, expiry or invalidation error", calls)
	}
}

func TestAllowanceModelsRespectMediaEntitlementAndPagination(t *testing.T) {
	e, fixture := mcpFixture(t, "Ultra", "object")
	fixture.catalog = append(fixture.catalog, mcpTool{Name: "models_explore", InputSchema: json.RawMessage(`{"type":"object"}`)})
	fixture.answers["models_explore"] = []string{
		`{"unlim":{"available":false},"items":[{"id":"seedance_2_5","supports_unlim":true}]}`,
		`{"unlim":{"available":true},"items":[{"id":"gpt_image_2","supports_unlim":true},{"id":"other","supports_unlim":false}],"has_more":true,"next_page_token":"more"}`,
		`{"items":[{"id":"nano_banana_pro","supports_unlim":true}]}`,
	}
	calls := 0
	fixture.onCall = func(name string, args map[string]any) {
		if name == "models_explore" {
			calls++
			if (calls == 1 && args["type"] != "video") || (calls > 1 && args["type"] != "image") || (calls == 3 && args["after"] != "more") {
				t.Fatalf("unexpected catalog request: %v", args)
			}
		}
	}
	for range 2 {
		info := accountInfo{WorkspaceID: "w", Plan: "Ultra"}
		if err := e.applyMCPAllowance(t.Context(), &info); err != nil || !info.MCPTrial || !slices.Equal(info.MCPUnlimModels, []string{"gpt_image_2", "nano_banana_pro"}) {
			t.Fatalf("allowances: %+v (%v)", info, err)
		}
	}
	if calls != 3 {
		t.Fatalf("cached probe issued %d calls", calls)
	}
}

func TestMCPAllowancePinsTrialGeneration(t *testing.T) {
	e, f := mcpFixture(t, "Ultra", "object")
	f.catalog = append(f.catalog, mcpTool{Name: "models_explore", InputSchema: json.RawMessage(`{"type":"object"}`)})
	f.answers["models_explore"] = []string{`{"unlim":{"available":true,"remaining":1}}`, `{"unlim":{"available":false}}`}
	f.answers["generate_video"] = []string{`{"job_id":"job-123"}`}
	f.answers["list_workspaces"] = []string{`{"workspaces":[{"id":"w","is_selected":true}]}`, `{"workspaces":[{"id":"w","is_selected":true}]}`}
	f.answers["balance"] = []string{`{"subscription_plan_type":"ultra","credits":10}`, `{"plan":"ultra","credits":10}`}
	issued := 0
	f.onCall = func(name string, args map[string]any) {
		if name == "generate_video" {
			issued++
			if args["params"].(map[string]any)["use_unlim"] != true {
				t.Fatal("charged a reserved trial")
			}
		}
	}
	req := GenerateRequest{Prompt: "wave", Model: "seedance_2_0", Seconds: "5", Size: "1280x720", ExpectedWorkspace: "w", TrialOnly: true}
	if _, err := e.Create(context.Background(), Account{}, req); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Create(context.Background(), Account{}, req); err == nil || issued != 1 {
		t.Fatal("retried without free allowance", err, issued)
	}
}

func TestMCPAllowanceLegacyAndOutage(t *testing.T) {
	e, f := mcpFixture(t, "Ultra", "object")
	i := accountInfo{Status: "ready", WorkspaceID: "w", MCPTrial: true}
	ctx := context.Background()
	if err := e.applyMCPAllowance(ctx, &i); err != nil || !i.MCPTrial || i.MCPUnlimAvailable != nil {
		t.Fatal(i, err)
	}
	f.catalog = append(f.catalog, mcpTool{Name: "models_explore", InputSchema: json.RawMessage(`{"type":"object"}`)})
	f.answers["models_explore"] = []string{`{"unlim":{"available":false}}`, `{"error":"service unavailable"}`}
	e.allowance.until = time.Time{}
	if err := e.applyMCPAllowance(ctx, &i); err != nil || !i.MCPTrial || i.MCPUnlimAvailable == nil || *i.MCPUnlimAvailable {
		t.Fatal("legacy active trial shouldn't be billed while exhausted", i, err)
	}
	e.allowance.until = time.Time{}
	if err := e.applyMCPAllowance(ctx, &i); err == nil {
		t.Fatal("outage treated as a paid plan")
	}
}
