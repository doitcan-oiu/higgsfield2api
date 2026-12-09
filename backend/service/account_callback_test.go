package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"higgsfield2api/backend/internal/workerlogin"
)

func TestManualAccountCallbackThroughAdminSession(t *testing.T) {
	t.Setenv("H2_MCP_CLIENT_ID", "")
	t.Setenv("H2_MCP_CLIENT_SECRET", "")
	a := Account{ID: "a", Home: t.TempDir()}
	auth := newMCPAuth(a)
	fixture := &authFixture{t: t, clientID: mcpDesktopClient}
	auth.httpClient = fixture.client
	worker := httptest.NewServer(newWorkerHandler(&simulatedHiggsfield{}, a, "worker-key", &workerAccounts{auth: auth, provider: testMCPInspector{auth}}))
	defer worker.Close()
	db, err := openStore(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	proxy := "http://auth-proxy.example.test:8080"
	if _, err := db.saveUpstreamProxy(context.Background(), "", "private", &proxy, 0); err != nil {
		t.Fatal(err)
	}
	w := remote{address: worker.URL, account: "a", token: "worker-key", client: workerClient()}
	g := gateway{store: db, workers: map[string]remote{"a": w, "b": w}}
	const adminKey = "private-admin-callback-fixture-key-only"
	handler, manager, err := buildConsole(&g, adminKey, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	var cookie *http.Cookie
	call := func(method, path, body, origin string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "http://remote.example:8080"+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if cookie != nil {
			r.AddCookie(cookie)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, r)
		if response.Code != want {
			t.Fatalf("%s %s: got %d, want %d", method, path, response.Code, want)
		}
		if strings.Contains(response.Body.String(), "synthetic-grant") {
			t.Fatal("admin response exposed the authorization code")
		}
		return response
	}
	const callbackPath = "/admin/api/accounts/a/login/callback"
	call("POST", callbackPath, `{}`, "", 401)
	session := call("POST", "/admin/api/session", `{"key":"`+adminKey+`"}`, "http://remote.example:8080", 200)
	cookie = session.Result().Cookies()[0]
	var pending loginInfo
	if err := json.Unmarshal(call("POST", "/admin/api/accounts/a/login", "", "", 200).Body.Bytes(), &pending); err != nil {
		t.Fatal(err)
	}
	query := pendingQuery(t, pending)
	state := query.Get("state")
	fixture.mu.Lock()
	fixture.challenge = query.Get("code_challenge")
	fixture.mu.Unlock()
	callbackURL := workerlogin.LoopbackCallbackURL + "?" + url.Values{"state": {state}, "code": {"synthetic-grant"}, "iss": {mcpIssuer}}.Encode()
	body, _ := json.Marshal(map[string]string{"url": callbackURL})
	call("POST", callbackPath, string(body), "https://other.example", 403)
	call("POST", "/admin/api/accounts/b/login/callback", string(body), "", 400)
	call("POST", "/admin/api/accounts/missing/login/callback", string(body), "", 404)
	call("POST", callbackPath, `{"url":`, "", 400)
	call("POST", callbackPath, `{"url":"","extra":true}`, "", 400)
	if got := auth.status().Status; got != "awaiting_authorization" {
		t.Fatalf("invalid admin submission altered the login: %s", got)
	}
	if got := call("POST", callbackPath, string(body), "http://remote.example:8080", 200).Body.String(); !strings.Contains(got, `"ok":true`) {
		t.Fatal("missing callback acknowledgement")
	}
	if got := auth.status().Status; got != "succeeded" {
		t.Fatalf("manual callback did not finish the PKCE exchange: %s", got)
	}
	call("POST", callbackPath, string(body), "", 400)
	automatic := httptest.NewRecorder()
	manager.Callback().ServeHTTP(automatic, httptest.NewRequest("GET", callbackURL, nil))
	if automatic.Code != 400 {
		t.Fatal("loopback callback replay was accepted")
	}
	fixture.mu.Lock()
	grants := fixture.grants
	fixture.mu.Unlock()
	if grants != 1 {
		t.Fatalf("authorization code was exchanged %d times", grants)
	}
	logs := call("GET", "/admin/api/logs", "", "", 200).Body.String()
	for _, secret := range []string{state, "synthetic-grant", "first-test-access", "first-test-refresh"} {
		if strings.Contains(logs, secret) {
			t.Fatal("admin audit exposed authorization material")
		}
	}
}

func TestManualCallbackValidationAndSingleConsumption(t *testing.T) {
	var deliveries atomic.Int32
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/internal/account/login/callback" {
			t.Error("unexpected worker request")
		}
		var reply workerlogin.Reply
		if json.NewDecoder(r.Body).Decode(&reply) != nil || !reply.Valid() {
			t.Error("invalid forwarded reply")
		}
		deliveries.Add(1)
		writeJSON(w, 200, struct{}{})
	}))
	defer worker.Close()
	manager := newAccountManager(func(id string) (remote, bool) {
		return remote{address: worker.URL, account: id, token: "test", client: workerClient()}, id == "a"
	}, nil)
	defer manager.Close()
	ctx := context.Background()
	const state = "pending-test-state-for-callback"
	key := sha256.Sum256([]byte(state))
	manager.routes[key] = loginRoute{account: "a", expires: time.Now().Add(time.Minute).Unix()}
	query := "state=" + state + "&code=synthetic-grant"
	valid := workerlogin.LoopbackCallbackURL + "?" + query
	invalid := []string{
		"", "/callback?" + query, "https://127.0.0.1:8766/callback?" + query,
		"http://remote.example:8766/callback?" + query,
		"http://127.0.0.1:8766.attacker.example/callback?" + query,
		"http://user@127.0.0.1:8766/callback?" + query,
		"http://127.0.0.1:8767/callback?" + query,
		"http://127.0.0.1:8766/other?" + query,
		"http://127.0.0.1:8766/%63allback?" + query,
		valid + "#fragment", valid + "#", valid + "&state=" + state,
		valid + "&code=duplicate", valid + "&error=access_denied", valid + "&error=",
		valid + "&iss=https://wrong-issuer.example", valid + "&iss=" + url.QueryEscape(mcpIssuer) + "&iss=" + url.QueryEscape(mcpIssuer),
		valid + "&invalid=%ZZ", valid + "&extra=" + strings.Repeat("a", 9200),
		workerlogin.CallbackURL + "?state=" + state + "&error=one&error=two",
		workerlogin.CallbackURL + "?state=" + state + "&code=",
		workerlogin.CallbackURL + "?state=" + state + "&code=bad%0Acode",
	}
	for i, raw := range invalid {
		if err := manager.CompleteLogin(ctx, "a", raw); err == nil {
			t.Fatalf("invalid callback %d accepted", i)
		}
	}
	if err := manager.CompleteLogin(ctx, "b", valid); err == nil {
		t.Fatal("accepted a callback pasted into another account")
	}
	expired := "expired-test-state-for-callback"
	manager.routes[sha256.Sum256([]byte(expired))] = loginRoute{account: "a", expires: time.Now().Add(-time.Second).Unix()}
	if err := manager.CompleteLogin(ctx, "a", workerlogin.CallbackURL+"?state="+expired+"&code=synthetic-grant"); err == nil {
		t.Fatal("accepted an expired authorization")
	}
	if deliveries.Load() != 0 {
		t.Fatal("invalid callback reached the worker")
	}
	if _, ok := manager.routes[key]; !ok {
		t.Fatal("invalid callback consumed the valid pending state")
	}
	// The manual endpoint and the loopback listener race for the same route.
	var successes atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if i == 0 {
				resp := httptest.NewRecorder()
				manager.Callback().ServeHTTP(resp, httptest.NewRequest("GET", valid, nil))
				if resp.Code == 200 {
					successes.Add(1)
				}
			} else if manager.CompleteLogin(ctx, "a", "  "+valid+"\n") == nil {
				successes.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if successes.Load() != 1 || deliveries.Load() != 1 {
		t.Fatal("callback was not consumed exactly once")
	}
	// A provider error is delivered through the same path and also consumed once.
	denied := "denied-test-state-for-callback"
	manager.routes[sha256.Sum256([]byte(denied))] = loginRoute{account: "a", expires: time.Now().Add(time.Minute).Unix()}
	deniedURL := workerlogin.CallbackURL + "?state=" + denied + "&error=access_denied&iss=" + url.QueryEscape(mcpIssuer)
	if err := manager.CompleteLogin(ctx, "a", deniedURL); err != nil {
		t.Fatal(err)
	}
	if err := manager.CompleteLogin(ctx, "a", deniedURL); err == nil || deliveries.Load() != 2 {
		t.Fatal("provider denial was not consumed exactly once")
	}
}
