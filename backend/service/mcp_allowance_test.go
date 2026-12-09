package service

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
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
		`{"unlim":{"available":false},"items":[{"id":"seedance_2_5","name":"Video","supports_unlim":true}]}`,
		`{"unlim":{"available":true},"items":[{"id":"gpt_image_2","name":"GPT Image 2","supports_unlim":true},{"id":"other","name":"Other","supports_unlim":false}],"next_page_token":"more"}`,
		`{"items":[{"id":"nano_banana_pro"}]}`,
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
		if !maps.Equal(info.MCPUnlimModelNames, map[string]string{"gpt_image_2": "GPT Image 2"}) {
			t.Fatalf("unexpected Unlimited model names: %v", info.MCPUnlimModelNames)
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

func TestStandaloneCatalogDoesNotGrantAnAllowance(t *testing.T) {
	e, f := mcpFixture(t, "Free", "object")
	f.catalog = append(f.catalog, mcpTool{Name: "models_list"})
	f.answers["models_list"] = []string{
		`{"free_gens":[{"remaining":3}],"items":[{"id":"seedance_2_5"}]}`, `{"items":[]}`,
	}
	info := accountInfo{WorkspaceID: "w", Plan: "Free"}
	if err := e.applyMCPAllowance(t.Context(), &info); err != nil || info.MCPUnlimAvailable != nil || info.hasFreeAllowance() || info.canPay() || !slices.Equal(info.MCPUnlimModels, []string{"seedance_2_5"}) {
		t.Fatalf("model capabilities changed account entitlements: %+v (%v)", info, err)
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

func TestExhaustingKnownTrialDoesNotEnableCredits(t *testing.T) {
	e, f := mcpFixture(t, "Ultra", "object")
	f.catalog = append(f.catalog, mcpTool{Name: "models_explore"})
	f.answers["models_explore"] = []string{`{"unlim":{"available":true}}`, `{"unlim":{"available":false}}`}
	info := accountInfo{Status: "ready", WorkspaceID: "w", Plan: "Ultra"}
	if err := e.applyMCPAllowance(t.Context(), &info); err != nil || !info.MCPTrial || info.canPay() {
		t.Fatal(info, err)
	}
	e.allowance.expirePositive()
	exhausted := accountInfo{Status: "ready", WorkspaceID: "w", Plan: "Ultra"}
	if err := e.applyMCPAllowance(t.Context(), &exhausted); err != nil || exhausted.hasFreeAllowance() || exhausted.canPay() {
		t.Fatal(exhausted, err)
	}
	p := project{ID: "pool", Accounts: []string{"trial"}}
	g := gateway{registry: &accountRegistry{cache: map[string]readinessCache{"trial": {info: exhausted}}}}
	tiers := g.generationAccounts(p, input{Model: "future-video"})
	if len(tiers.regular)+len(tiers.trial) != 0 {
		t.Fatal("exhausted trial eligible for another automatic generation", tiers)
	}
	exhausted.subscriptionTrial = subscriptionTrial{Source: "upstream", Lifecycle: "active"}
	if err := e.applyMCPAllowance(t.Context(), &exhausted); err != nil || !exhausted.canPay() {
		t.Fatal("confirmed subscription conversion ignored", exhausted, err)
	}
}

func TestAccountInspectionPreservesMCPTrialExpiry(t *testing.T) {
	for _, tc := range []struct {
		name, catalog string
		expiresAt     int64
		available     bool
	}{
		{"active", `{"available":true,"expires_at":"2099-01-01T00:00:00Z"}`, 4070908800, true},
		{"expired", `{"available":true,"expires_at":"2000-01-01T00:00:00Z"}`, 946684800, false},
		{"unavailable expired", `{"available":false,"expires_at":"2000-01-01T08:00:00+08:00"}`, 946684800, false},
		{"exhausted", `{"available":true,"remaining":0,"expires_at":4070908800}`, 4070908800, false},
		{"unavailable milliseconds", `{"available":false,"expires_at":4070908800000}`, 4070908800, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, f := mcpFixture(t, "Free", "object")
			f.catalog = append(f.catalog, mcpTool{Name: "models_explore"})
			f.answers["models_explore"] = []string{`{"unlim":` + tc.catalog + `,"items":[]}`, `{"unlim":` + tc.catalog + `,"items":[]}`}
			info, err := e.inspect(t.Context())
			if err != nil || info.Status != "ready" || info.TrialExpiresAt != tc.expiresAt || info.MCPUnlimAvailable == nil || *info.MCPUnlimAvailable != tc.available || info.MCPTrial != tc.available {
				t.Fatalf("inspection: %+v, %v", info, err)
			}
			// The worker response must keep the date even when its active flag is omitted.
			raw, err := json.Marshal(info)
			if err != nil {
				t.Fatal(err)
			}
			var decoded accountInfo
			if err := json.Unmarshal(raw, &decoded); err != nil || decoded.TrialExpiresAt != tc.expiresAt {
				t.Fatalf("worker response lost expiry: %s (%v)", raw, err)
			}
		})
	}
}

func TestMCPMediaExpiryUsesAvailableCatalog(t *testing.T) {
	for _, tc := range []struct {
		name, video, image string
		expiresAt          int64
	}{
		{"available image", `{"available":false,"expires_at":946684800}`, `{"available":true,"expires_at":4070908800}`, 4070908800},
		{"available without expiry", `{"available":true}`, `{"available":false,"expires_at":946684800}`, 0},
		{"earliest available", `{"available":true,"expires_at":4070908900}`, `{"available":true,"expires_at":4070908800}`, 4070908800},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, f := mcpFixture(t, "Free", "object")
			f.catalog = append(f.catalog, mcpTool{Name: "models_explore"})
			f.answers["models_explore"] = []string{`{"unlim":` + tc.video + `,"items":[]}`, `{"unlim":` + tc.image + `,"items":[]}`}
			info, err := e.inspect(t.Context())
			if err != nil || !info.MCPTrial || info.TrialExpiresAt != tc.expiresAt {
				t.Fatalf("mixed media allowances: %+v (%v)", info, err)
			}
		})
	}
}

func TestUnavailableMCPAllowanceIgnoresInvalidExpiry(t *testing.T) {
	for _, stamp := range []string{`0`, `""`, `"invalid"`, `-1`, `{}`} {
		for _, available := range []bool{false, true} {
			raw, _ := json.Marshal(map[string]any{"unlim": map[string]any{"available": available, "expires_at": json.RawMessage(stamp)}})
			var object toolObject
			if err := json.Unmarshal(raw, &object); err != nil {
				t.Fatal(err)
			}
			got, err := catalogAllowance(object)
			if available {
				if err == nil {
					t.Fatalf("invalid expiry enabled an allowance: %s", raw)
				}
			} else if err != nil || got.available == nil || *got.available || got.expiresAt != 0 {
				t.Fatalf("unavailable allowance: %s => %+v (%v)", raw, got, err)
			}
		}
	}
}
