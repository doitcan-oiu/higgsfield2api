package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestMCPModelCatalogPaginationAndContract(t *testing.T) {
	e, f := mcpFixture(t, "Free", "object")
	f.catalog = append(f.catalog, mcpTool{Name: "models_explore"})
	f.answers["models_explore"] = []string{
		`{"items":[{"id":"future-video","name":"Future","supports_unlim":true,"duration_range":{"min":2,"max":30},"parameters":[{"name":"duration","min":2,"max":30}],"medias":[{"role":"video_references","max":3}],"checkout_url":"private","email":"private"},{"id":"paid-only","supports_unlim":false}],"has_more":true,"next_page_token":"next"}`,
		`{"items":[{"id":"future-video","supports_unlim":true},{"id":"other-video","supports_unlim":true}]}`,
		`{"items":[{"id":"future-image","supports_unlim":true}]}`,
	}
	calls := 0
	f.onCall = func(name string, args map[string]any) {
		if name != "models_explore" {
			t.Fatalf("catalog performed non-read-only operation %s", name)
		}
		calls++
		if args["unlim"] != true || args["action"] != "list" || args["limit"] != 100 || (calls < 3 && args["type"] != "video") || (calls == 3 && args["type"] != "image") || (calls == 2 && args["after"] != "next") {
			t.Fatalf("unexpected catalog params: %v", args)
		}
	}
	catalog, err := e.modelCatalog(context.Background(), true)
	if err != nil || catalog.Source != "upstream" || len(catalog.Models) != 3 || calls != 3 {
		t.Fatalf("catalog=%+v calls=%d error=%v", catalog, calls, err)
	}
	entry := catalog.Models[0]
	if entry["id"] != "future-video" || entry["type"] != "video" || entry["duration_range"] == nil || entry["parameters"] == nil || entry["medias"] == nil || entry["checkout_url"] != nil || entry["email"] != nil {
		t.Fatalf("contract lost fields or leaked metadata: %+v", entry)
	}
}

func TestStandaloneModelListUsesFilteredCursorPages(t *testing.T) {
	e, fixture := mcpFixture(t, "Free", "object")
	fixture.catalog = append(fixture.catalog, mcpTool{Name: "models_list"})
	fixture.answers["models_list"] = []string{
		`{"items":[{"id":"first-video"},{"id":"paid-only","supports_unlim":false},{"id":"speech","output_type":"audio"}],"next_page_token":"page-two"}`,
		`{"items":[{"id":"second-video"}]}`,
		`{"items":[{"id":"first-image"}]}`,
	}
	fixture.onCall = func(name string, args map[string]any) {
		if name != "models_list" || args["action"] != nil || args["unlim"] != true || (args["after"] != nil && args["after"] != "page-two") {
			t.Fatalf("unexpected standalone list call: %s %+v", name, args)
		}
	}
	catalog, err := e.modelCatalog(t.Context(), true)
	if err != nil || catalog.Source != "upstream" || !catalog.UnlimitedOnly {
		t.Fatalf("standalone catalog=%+v error=%v", catalog, err)
	}
	var ids []string
	for _, entry := range catalog.Models {
		if entry["supports_unlim"] != true {
			t.Fatalf("filtered model lost its Unlimited capability: %+v", entry)
		}
		ids = append(ids, entry["id"].(string))
	}
	if !slices.Equal(ids, []string{"first-video", "second-video", "first-image"}) {
		t.Fatalf("incomplete or unfiltered model ids: %v", ids)
	}
}

func TestPaginatedModelContractsCanExceedOrdinaryWorkerResponseLimit(t *testing.T) {
	e, f := mcpFixture(t, "Plus", "object")
	f.catalog = append(f.catalog, mcpTool{Name: "models_explore"})
	description := strings.Repeat("model parameter documentation ", 40000)
	page := func(id string, more bool) string {
		data, err := json.Marshal(map[string]any{
			"items":    []map[string]any{{"id": id, "parameters": []map[string]any{{"name": "mode", "description": description}}}},
			"has_more": more, "next_page_token": "next",
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	f.answers["models_explore"] = []string{page("model-one", true), page("model-two", false), `{"items":[]}`}
	catalog, err := e.modelCatalog(context.Background(), false)
	if err != nil || len(catalog.Models) != 2 {
		t.Fatalf("paginated directory: models=%d error=%v", len(catalog.Models), err)
	}
	body, err := json.Marshal(catalog)
	if err != nil || len(body) <= 2<<20 || len(body) > maxModelCatalogBytes {
		t.Fatalf("invalid large-directory fixture: bytes=%d error=%v", len(body), err)
	}
	worker := remote{account: "a", address: "http://worker.test", client: &http.Client{Transport: mediaTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
	})}}
	var got modelCatalog
	if err := worker.call(context.Background(), http.MethodGet, "/internal/models?unlim=false", nil, &got); err != nil || len(got.Models) != 2 {
		t.Fatalf("large directory failed gateway transport: models=%d error=%v", len(got.Models), err)
	}
	if err := worker.call(context.Background(), http.MethodGet, "/internal/balance", nil, &got); err == nil {
		t.Fatal("directory-specific limit widened unrelated worker responses")
	}
}

func TestCatalogModelIdentifierMatchesNativeRequests(t *testing.T) {
	for _, tc := range []struct {
		id   string
		want bool
	}{
		{"future/model:1.2", true}, {strings.Repeat("m", 160), true}, {strings.Repeat("m", 161), false}, {"invalid model", false},
	} {
		if validCatalogModelID(tc.id) != tc.want || (validateNativeModel(tc.id) == nil) != tc.want {
			t.Fatalf("model catalog and request boundaries disagree on %q", tc.id)
		}
	}
}

func TestUncachedWorkerCatalogDetectsTrialWithoutSelectingWorkspace(t *testing.T) {
	for _, tc := range []struct {
		name, plan                         string
		selected, allowance, wantUnlimited bool
	}{
		{"static trial", "Ultra", true, true, true},
		{"static paid", "Plus", true, false, false},
		{"no selected workspace", "Plus", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, f := mcpFixture(t, tc.plan, "object")
			f.catalog = append(f.catalog, mcpTool{Name: "models_explore"})
			if !tc.selected {
				f.answers["list_workspaces"] = []string{`{"workspaces":[{"id":"workspace-1","is_selected":false}]}`}
			}
			var responses []string
			if tc.selected {
				available := "false"
				if tc.allowance {
					available = "true"
				}
				responses = append(responses, `{"unlim":{"available":`+available+`},"items":[{"id":"future-video","supports_unlim":true}]}`, `{"unlim":{"available":`+available+`},"items":[]}`)
			}
			responses = append(responses, `{"items":[{"id":"future-video","supports_unlim":true},{"id":"paid-only","supports_unlim":false}]}`, `{"items":[]}`)
			f.answers["models_explore"] = responses
			f.onCall = func(name string, args map[string]any) {
				if name != "models_explore" && name != "list_workspaces" && (name != "balance" || !tc.selected) {
					t.Fatalf("catalog performed an unexpected account operation: %s", name)
				}
			}
			worker := newWorkerHandler(e, Account{ID: "static"}, "worker-token", nil)
			g := gateway{workers: map[string]remote{"static": {account: "static", token: "worker-token", address: "http://worker.test", client: &http.Client{Transport: mediaTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.RawQuery != "" {
					t.Errorf("uncached scope received a guessed hint: %s", req.URL)
				}
				w := httptest.NewRecorder()
				worker.ServeHTTP(w, req)
				return w.Result(), nil
			})}}}}
			w := httptest.NewRecorder()
			g.models(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil), project{ID: "studio", Accounts: []string{"static"}})
			if w.Code != 200 || !strings.Contains(w.Body.String(), "future-video") || strings.Contains(w.Body.String(), "paid-only") == tc.wantUnlimited {
				t.Fatalf("uncached worker scope mismatch: %d %s", w.Code, w.Body)
			}
		})
	}
}

func TestNativeTrialWithoutModelCatalogStillPinsUnlimited(t *testing.T) {
	info := accountInfo{Status: "ready", MCPTrial: true, WorkspaceID: "workspace-1"}
	g := gateway{registry: &accountRegistry{cache: map[string]readinessCache{"trial": {info: info}}}}
	in := input{Model: "seedance_2_5", Prompt: "edit the scene", Params: map[string]any{"mode": "video_edit", "duration": 6}}
	tiers := g.generationAccounts(project{ID: "pool", Accounts: []string{"trial"}}, in)
	if !slices.Equal(tiers.trial, []string{"trial"}) || len(tiers.regular) != 0 {
		t.Fatalf("native trial omitted without legacy catalog: %+v", tiers)
	}
	e, f := mcpFixture(t, "MCP Free Trial", "object")
	f.answers["generate_video"] = []string{`{"job_id":"native-job"}`}
	f.onCall = func(name string, args map[string]any) {
		if name == "generate_video" && args["params"].(map[string]any)["use_unlim"] != true {
			t.Fatal("native trial charged credits")
		}
	}
	id, err := e.Create(context.Background(), Account{}, GenerateRequest{Model: in.Model, Prompt: in.Prompt, Params: in.Params, TrialOnly: true, ExpectedWorkspace: "workspace-1"})
	if err != nil || id != "native-job" {
		t.Fatalf("native trial submission=%q error=%v", id, err)
	}
}

func TestMCPModelCatalogEmptyAndBadPagination(t *testing.T) {
	for _, tc := range []struct {
		name    string
		answers []string
		bad     bool
	}{
		{"empty catalog", []string{`{"items":[]}`, `{"items":[]}`}, false},
		{"missing items", []string{`{"unlim":{"available":true}}`}, true},
		{"missing token", []string{`{"items":[],"has_more":true}`}, true},
		{"repeated token", []string{`{"items":[],"has_more":true,"next_page_token":"same"}`, `{"items":[],"has_more":true,"next_page_token":"same"}`}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, f := mcpFixture(t, "Plus", "object")
			f.catalog = append(f.catalog, mcpTool{Name: "models_explore"})
			f.answers["models_explore"] = tc.answers
			catalog, err := e.modelCatalog(context.Background(), false)
			if (err != nil) != tc.bad || (!tc.bad && (catalog.Source != "upstream" || len(catalog.Models) != 0)) {
				t.Fatalf("catalog=%+v error=%v", catalog, err)
			}
		})
	}
	e, _ := mcpFixture(t, "Plus", "object")
	if result, err := e.modelCatalog(context.Background(), false); err != nil || result.Source != "legacy" || len(result.Models) == 0 {
		t.Fatalf("old MCP compatibility: %+v %v", result, err)
	}
}

func TestGatewayModelsAreProjectScopedAndTrialFiltered(t *testing.T) {
	available := true
	g := gateway{workers: map[string]remote{}, projects: map[[32]byte]project{}, registry: &accountRegistry{cache: map[string]readinessCache{
		"trial":   {info: accountInfo{Status: "ready", MCPUnlimAvailable: &available}},
		"paid":    {info: accountInfo{Status: "ready", Plan: "Plus", MCPUnlimAvailable: &available, subscriptionTrial: subscriptionTrial{Source: "upstream", Lifecycle: "active"}}},
		"private": {info: accountInfo{Status: "ready", Plan: "Plus"}},
	}}}
	g.projects[sha256.Sum256([]byte("studio-key"))] = project{ID: "studio", Accounts: []string{"trial", "paid"}}
	g.projects[sha256.Sum256([]byte("private-key"))] = project{ID: "private", Accounts: []string{"private"}}
	for _, id := range []string{"trial", "paid", "private"} {
		g.workers[id] = remote{account: id, address: "http://worker.test", client: &http.Client{Transport: mediaTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != "/internal/models" || (req.URL.Query().Get("unlim") == "true") != (id == "trial") {
				t.Errorf("unexpected worker directory request: %s %s", id, req.URL)
			}
			var body string
			switch id {
			case "trial":
				body = `{"source":"upstream","models":[{"id":"new-video","type":"video","supports_unlim":true,"parameters":[{"name":"duration","max":42}],"email":"private"},{"id":"not-free","type":"video","supports_unlim":false}]}`
			case "paid":
				body = `{"source":"upstream","models":[{"id":"new-video","type":"video","supports_unlim":false},{"id":"new-image","type":"image","supports_unlim":false}]}`
			default:
				body = `{"source":"upstream","models":[{"id":"private-model","type":"video"}]}`
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}}
	}
	for _, tc := range []struct {
		key string
		ids []string
	}{
		{"studio-key", []string{"new-image", "new-video"}},
		{"private-key", []string{"private-model"}},
	} {
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set("Authorization", "Bearer "+tc.key)
		w := httptest.NewRecorder()
		g.handler().ServeHTTP(w, req)
		var result struct {
			Data   []struct{ ID string }
			Source string `json:"catalog_source"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != 200 || result.Source != "upstream" {
			t.Fatalf("directory=%s status=%d error=%v", w.Body, w.Code, err)
		}
		var ids []string
		for _, row := range result.Data {
			ids = append(ids, row.ID)
		}
		if !slices.Equal(ids, tc.ids) || strings.Contains(w.Body.String(), "email") {
			t.Fatalf("project directory leaked or lost a model: %s", w.Body)
		}
		if tc.key == "studio-key" && !strings.Contains(w.Body.String(), `"parameters":[{"max":42,"name":"duration"}]`) {
			t.Fatalf("aggregation dropped a model's live parameter contract: %s", w.Body)
		}
	}
}

func TestGatewayModelCatalogLegacyFallbackIsNotAnOutageFallback(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		wantStatus int
		legacy     bool
	}{
		{"old worker", 404, "404 page not found", 200, true},
		{"auth failure", 401, "unauthorized", 502, false},
		{"upstream outage", 502, `{"Status":502,"Message":"provider unavailable"}`, 502, false},
		{"empty live catalog", 200, `{"source":"upstream","models":[]}`, 200, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gateway{workers: map[string]remote{"a": {account: "a", address: "http://worker.test", client: &http.Client{Transport: mediaTransport(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})}}}}
			w := httptest.NewRecorder()
			g.models(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil), project{ID: "studio", Accounts: []string{"a"}})
			if w.Code != tc.wantStatus || (strings.Contains(w.Body.String(), `"catalog_source":"legacy"`)) != tc.legacy {
				t.Fatalf("status=%d body=%s", w.Code, w.Body)
			}
		})
	}
}

func TestDynamicUnlimitedModelRoutingAndWorkerBilling(t *testing.T) {
	available := true
	info := accountInfo{Status: "ready", WorkspaceID: "workspace-1", Plan: "Ultra", MCPTrial: true, MCPUnlimAvailable: &available, MCPUnlimModels: []string{"future-video"}}
	g := gateway{registry: &accountRegistry{cache: map[string]readinessCache{"trial": {info: info}}}}
	p := project{ID: "pool", Accounts: []string{"trial"}}
	if tiers := g.eligibleAccounts(p, "future-video", false, false); !slices.Equal(tiers.trial, []string{"trial"}) || len(tiers.regular) != 0 {
		t.Fatalf("dynamic trial model was discarded: %+v", tiers)
	}
	if tiers := g.eligibleAccounts(p, "other", false, false); len(tiers.trial)+len(tiers.regular) != 0 {
		t.Fatalf("trial selected for an absent model: %+v", tiers)
	}
	if tiers := g.eligibleAccounts(p, "other", false, true); len(tiers.trial)+len(tiers.regular) != 1 {
		t.Fatalf("strict request was blocked by local model list: %+v", tiers)
	}
	e, f := mcpFixture(t, "Ultra", "object")
	f.catalog = append(f.catalog, mcpTool{Name: "models_explore"})
	f.answers["models_explore"] = []string{`{"unlim":{"available":true},"items":[{"id":"future-video","supports_unlim":true}]}`, `{"unlim":{"available":true},"items":[]}`}
	free, err := e.generationBilling(context.Background(), "future-video", "workspace-1", "", true, false, false)
	if err != nil || !free {
		t.Fatalf("dynamic model billing=%v error=%v", free, err)
	}
	f.answers["list_workspaces"] = []string{`{"workspaces":[{"id":"workspace-1","is_selected":true}]}`}
	f.answers["balance"] = []string{`{"plan":"Ultra","credits":100}`}
	_, err = e.generationBilling(context.Background(), "other", "workspace-1", "", true, false, false)
	var refusal *UpstreamError
	if !errors.As(err, &refusal) || refusal.Status != 403 {
		t.Fatalf("reserved trial fell back to credits: %v", err)
	}
}

func TestExplicitUnlimitedDefersUnknownCombinationsWithoutCreditFallback(t *testing.T) {
	e, f := mcpFixture(t, "Plus", "object")
	free, err := e.generationBilling(context.Background(), "future-video", "workspace-1", "", false, false, true)
	if err != nil || !free {
		t.Fatalf("explicit Unlimited did not stay free: %v %v", free, err)
	}
	f.answers["generate_video"] = []string{`{"error":"use_unlim_not_available"}`}
	calls := 0
	f.onCall = func(name string, args map[string]any) {
		if name == "generate_video" {
			calls++
			if args["params"].(map[string]any)["use_unlim"] != true {
				t.Fatal("explicit Unlimited became a credit-funded call")
			}
		}
	}
	_, err = e.submitGeneration(context.Background(), "generate_video", map[string]any{"model": "future-video", "mode": "new-mode", "use_unlim": free}, free)
	var failure *UpstreamError
	if calls != 1 || !errors.As(err, &failure) || !failure.UnlimitedRejected || failure.Uncertain {
		t.Fatalf("provider refusal was not final: calls=%d error=%v", calls, err)
	}
}
