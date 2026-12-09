package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"higgsfield2api/backend/internal/workerlogin"
)

func TestOneClickOnboardingCancelAndComplete(t *testing.T) {
	var mu sync.Mutex
	flows := map[string]loginInfo{}
	authorized := map[string]bool{}
	virtualPool := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		id := r.Header.Get("X-Worker-ID")
		path := strings.TrimPrefix(r.URL.Path, "/accounts/"+id)
		switch r.Method + " " + path {
		case "PUT ":
			flows[id] = loginInfo{Status: "idle"}
			writeJSON(w, 200, struct{}{})
		case "DELETE ":
			delete(flows, id)
			delete(authorized, id)
			writeJSON(w, 200, struct{}{})
		case "POST /internal/account/login":
			params := url.Values{"response_type": {"code"}, "client_id": {"registered-test"}, "prompt": {"login"}, "max_age": {"0"}, "state": {"state-" + id}, "code_challenge": {"fake-challenge"}, "code_challenge_method": {"S256"}, "redirect_uri": {workerlogin.CallbackURL}}
			flows[id] = loginInfo{Status: "awaiting_authorization", ExpiresAt: time.Now().Add(time.Minute).Unix(), AuthorizeURL: mcpAuthorizeURL + "?" + params.Encode()}
			writeJSON(w, 200, flows[id])
		case "GET /internal/account/login":
			writeJSON(w, 200, flows[id])
		case "DELETE /internal/account/login":
			flows[id] = loginInfo{Status: "canceled"}
			writeJSON(w, 200, struct{}{})
		case "POST /internal/account/login/callback":
			flows[id] = loginInfo{Status: "succeeded"}
			authorized[id] = true
			writeJSON(w, 200, struct{}{})
		case "GET /internal/account":
			info := accountInfo{Status: "login_required"}
			if authorized[id] {
				info = accountInfo{Status: "ready", Configured: true, WorkspaceID: "billing", Email: "admin@example.test"}
			}
			writeJSON(w, 200, info)
		case "GET /internal/balance":
			writeJSON(w, 200, map[string]int{"credits": 10})
		default:
			http.NotFound(w, r)
		}
	}))
	defer virtualPool.Close()
	ctx := context.Background()
	db, err := openStore(filepath.Join(t.TempDir(), "accounts.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	t.Setenv("TEST_POOL_CLIENT_KEY", "private-project-key-for-onboarding")
	configPath := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(configPath, []byte(`{"projects":[{"id":"pool","key_env":"TEST_POOL_CLIENT_KEY"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, workers, projects, err := loadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.InitPolicy(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	p := cfg.Projects[0]
	g := &gateway{store: db, cfg: cfg, workers: workers, projects: projects}
	if err = g.initRegistry(ctx, "", ""); err == nil {
		t.Fatal("accepted dynamic-only configuration without a pool worker")
	}
	if err = g.initRegistry(ctx, virtualPool.URL, "separate-pool-private-key-for-test"); err != nil {
		t.Fatal(err)
	}
	handler, manager, err := buildConsole(g, "admin-private-key-for-onboarding-test", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	var cookie *http.Cookie
	call := func(method, path, body string, code int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("%s %s: got %d: %s", method, path, w.Code, w.Body.String())
		}
		return w
	}
	call("POST", "/admin/api/accounts/onboard", "{}", 401)
	cookie = call("POST", "/admin/api/session", `{"key":"admin-private-key-for-onboarding-test"}`, 200).Result().Cookies()[0]
	start := func(body string) onboardingResult {
		t.Helper()
		w := call("POST", "/admin/api/accounts/onboard", body, 201)
		var result onboardingResult
		if json.Unmarshal(w.Body.Bytes(), &result) != nil || result.ID == "" || !result.Login.Active() {
			t.Fatal("missing signup URL")
		}
		return result
	}
	call("POST", "/admin/api/accounts/onboard", `{"proxy":{"mode":"private","url":"invalid"}}`, 400)
	private := `{"proxy":{"mode":"private","connection":{"protocol":"http","host":"proxy.example","port":"8181","username":"u@example","password":"p%ss"}}}`
	first := start(private)
	if got, err := db.effectiveUpstreamProxy(ctx, first.ID); err != nil || got != "http://u%40example:p%25ss@proxy.example:8181" {
		t.Fatal("first authorization did not retain its requested proxy")
	}
	if again := start(`{"proxy":{"mode":"private","url":"http://u%40example:p%25ss@proxy.example:8181"}}`); again != first {
		t.Fatal("duplicate signup created another temporary account")
	}
	call("POST", "/admin/api/accounts/onboard", "{}", 409)
	call("DELETE", "/admin/api/accounts/"+first.ID+"/login", "", 200)
	if g.isManaged(first.ID) {
		t.Fatal("canceled first-time authorization left an account")
	}
	second := start("{}")
	if second.ID == first.ID {
		t.Fatal("reused retired account identifier")
	}
	callback := httptest.NewRecorder()
	manager.Callback().ServeHTTP(callback, httptest.NewRequest("GET", workerlogin.CallbackURL+"?state=state-"+second.ID+"&code=test-grant", nil))
	if callback.Code != 200 {
		t.Fatal("callback failed", callback.Code)
	}
	deadline := time.Now().Add(8 * time.Second)
	for {
		eligible, err := g.poolAccounts(ctx, p)
		if err == nil && len(eligible) == 1 && eligible[0] == second.ID {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("account was not automatically added to rotation", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	page := call("GET", "/admin/api/account-loads?q=ADMIN%40example.test&page=1&limit=5", "", 200)
	var loads accountLoadPage
	if json.Unmarshal(page.Body.Bytes(), &loads) != nil || len(loads.Items) != 1 || loads.ReadyAccounts != 1 || loads.Items[0].ID != second.ID || !loads.Items[0].Deletable || loads.Items[0].Onboarding {
		t.Fatal("unexpected load projection", page.Body.String())
	}
	balance := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/balance", nil)
	r.Header.Set("Authorization", "Bearer "+os.Getenv("TEST_POOL_CLIENT_KEY"))
	handler.ServeHTTP(balance, r)
	var result struct {
		Accounts map[string]struct{ Credits int }
	}
	if balance.Code != 200 || json.Unmarshal(balance.Body.Bytes(), &result) != nil || len(result.Accounts) != 1 || result.Accounts[second.ID].Credits != 10 {
		t.Fatalf("pool API key did not route to the authorized account: %s", balance.Body.String())
	}
	call("DELETE", "/admin/api/accounts/"+second.ID, "", 200)
	if g.isManaged(second.ID) {
		t.Fatal("deleted account still in pool")
	}
}
