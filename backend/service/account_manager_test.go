package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"higgsfield2api/backend/internal/workerlogin"
)

func TestAccountDetailsReadAudioCatalogWithoutAffectingRouting(t *testing.T) {
	e, f := mcpFixture(t, "MCP Free Trial", "object")
	f.catalog = append(f.catalog, mcpTool{Name: "models_list"}, mcpTool{Name: "models_explore"})
	f.answers["models_explore"] = []string{
		`{"items":[{"id":"trial_video","name":"Trial Video"}]}`,
		`{"items":[{"id":"trial_image","name":"Trial Image"}]}`,
	}
	f.answers["models_list"] = []string{
		`{"items":[{"id":"speech","name":"Speech"},{"id":"paid_audio","supports_unlim":false}],"next_page_token":"more"}`,
		`{"items":[{"id":"music","name":"Music"}]}`,
		`{"error":"audio catalog unavailable"}`,
	}
	var kinds []string
	f.onCall = func(name string, args map[string]any) {
		if name == "models_list" || name == "models_explore" {
			if args["unlim"] != true {
				t.Fatal("expected an Unlimited catalog query", args)
			}
			kinds = append(kinds, args["type"].(string))
		}
	}
	handler := newWorkerHandler(e, Account{ID: "a"}, "worker-key", &workerAccounts{auth: e.auth, provider: e})
	w := remote{address: "http://worker.test", account: "a", token: "worker-key", client: &http.Client{Transport: mediaTransport(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		return rec.Result(), nil
	})}}
	var ready accountInfo
	if err := w.call(t.Context(), http.MethodGet, "/internal/account", nil, &ready); err != nil || !slices.Equal(kinds, []string{"video", "image"}) || ready.MCPUnlimAudioModels != nil {
		t.Fatalf("readiness fetched audio: %v, %v", kinds, err)
	}
	m := newAccountManager(func(string) (remote, bool) { return w, true }, nil)
	defer m.Close()
	d, err := m.Inspect(t.Context(), "a")
	want := []catalogModelLabel{{ID: "speech", Name: "Speech"}, {ID: "music", Name: "Music"}}
	if err != nil || !slices.Equal(d.MCPUnlimAudioModels, want) || !slices.Equal(d.MCPUnlimModels, []string{"trial_video", "trial_image"}) || d.MCPUnlimModelNames["trial_image"] != "Trial Image" {
		t.Fatalf("account model details: %+v, %v", d, err)
	}
	d, err = m.Inspect(t.Context(), "a")
	if err != nil || d.Status != "ready" || d.MCPUnlimAudioModels != nil || !d.trialSupports("trial_image") {
		t.Fatalf("optional audio lookup affected account: %+v, %v", d, err)
	}
}

type testMCPInspector struct{ auth *mcpAuth }

func (s testMCPInspector) inspect(ctx context.Context) (accountInfo, error) {
	if !s.auth.configured() {
		return accountInfo{Status: "login_required"}, nil
	}
	if _, err := s.auth.token(ctx); err != nil {
		return accountInfo{}, err
	}
	credits := 0.0
	return accountInfo{Status: "ready", Configured: true, Email: "tester@example.org", Plan: "plus", Credits: &credits,
		WorkspaceID: "workspace-one", Workspaces: []workspaceInfo{{ID: "workspace-one", Name: "Private"}}}, nil
}

func (s testMCPInspector) setWorkspace(ctx context.Context, id string) error {
	if _, err := s.auth.token(ctx); err != nil {
		return err
	}
	if id != "workspace-one" {
		return &UpstreamError{Status: 400, Message: "not a member"}
	}
	return nil
}

func pendingQuery(t *testing.T, pending loginInfo) url.Values {
	t.Helper()
	u, err := url.Parse(pending.AuthorizeURL)
	if err != nil {
		t.Fatal("invalid provider URL")
	}
	return u.Query()
}

func TestWebAccountLoginWorkspaceAndLeases(t *testing.T) {
	t.Setenv("H2_MCP_CLIENT_ID", "")
	t.Setenv("H2_MCP_CLIENT_SECRET", "")
	const route = "http://auth-proxy.example.test:8080"
	a := Account{ID: "a", Home: t.TempDir()}
	auth := newMCPAuth(a)
	fixture := &authFixture{t: t, clientID: mcpDesktopClient}
	auth.httpClient = fixture.client
	workerAdmin := &workerAccounts{auth: auth, provider: testMCPInspector{auth}}
	worker := httptest.NewServer(newWorkerHandler(&simulatedHiggsfield{}, a, "worker-key", workerAdmin))
	defer worker.Close()
	db, err := openStore(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	w := remote{address: worker.URL, account: a.ID, token: "worker-key", client: workerClient(), proxyFor: func(context.Context, string) (string, error) { return route, nil }}
	m := newAccountManager((&gateway{workers: map[string]remote{"a": w}}).worker, db)
	defer m.Close()
	completions := make(chan string, 2)
	m.completed = func(id, status string) { completions <- id + "/" + status }
	ctx := context.Background()
	info, err := m.Inspect(ctx, "a")
	if err != nil || info.Status != "login_required" {
		t.Fatalf("before login: %+v, %v", info, err)
	}
	pending, err := m.StartLogin(ctx, "a")
	if err != nil || pending.Status != "awaiting_authorization" || pending.ExpiresAt <= time.Now().Unix() {
		t.Fatalf("start: %+v, %v", pending, err)
	}
	state, err := workerlogin.AuthorizationState(pending.AuthorizeURL)
	if err != nil {
		t.Fatal(err)
	}
	fixture.mu.Lock()
	fixture.challenge = pendingQuery(t, pending).Get("code_challenge")
	fixture.mu.Unlock()
	badLink, err := url.Parse(pending.AuthorizeURL)
	if err != nil {
		t.Fatal(err)
	}
	query := badLink.Query()
	query.Add("redirect_uri", "http://localhost:18743/callback")
	badLink.RawQuery = query.Encode()
	if _, err := workerlogin.AuthorizationState(badLink.String()); err == nil {
		t.Fatal("accepted an ambiguous MCP redirect")
	}
	query.Set("redirect_uri", "http://localhost:18743/callback")
	badLink.RawQuery = query.Encode()
	if _, err := workerlogin.AuthorizationState(badLink.String()); err == nil {
		t.Fatal("accepted the unregistered MCP redirect")
	}
	if _, err = db.BeginAccountChange(ctx, "a", time.Minute); !errors.Is(err, ErrAccountBusy) {
		t.Fatal("login did not hold the maintenance lease")
	}

	callback := func(host, st string, intended int, issuers ...string) {
		t.Helper()
		q := url.Values{"state": {st}, "code": {"synthetic-grant"}}
		if len(issuers) > 0 {
			q["iss"] = issuers
		}
		req := httptest.NewRequest("GET", "http://"+host+"/callback?"+q.Encode(), nil)
		resp := httptest.NewRecorder()
		m.Callback().ServeHTTP(resp, req)
		if resp.Code != intended || strings.Contains(resp.Body.String(), "synthetic-grant") {
			t.Fatalf("callback %s: %d %s", host, resp.Code, resp.Body.String())
		}
	}
	callback("unrelated.example", state, 404)
	callback("localhost:18743", state, 404)
	callback("localhost:8766", "unrelated-state", 400)
	callback("localhost:8766", state, 400, "https://wrong-issuer.invalid")
	callback("localhost:8766", state, 400, mcpIssuer, mcpIssuer)
	callback("127.0.0.1:8766", state, 200, mcpIssuer)
	callback("localhost:8766", state, 400)
	deadline := time.Now().Add(8 * time.Second)
	for {
		// Deliberately avoid LoginStatus: the background watcher must release
		// this lease even if the administrator closes the page after approval.
		token, err := db.BeginAccountChange(ctx, "a", time.Minute)
		if err == nil {
			db.EndAccountChange(ctx, "a", token)
			break
		}
		if !errors.Is(err, ErrAccountBusy) || time.Now().After(deadline) {
			t.Fatal("login lease was not released", err)
		}
		time.Sleep(25 * time.Millisecond)
	}
	status, err := m.LoginStatus(ctx, "a")
	if err != nil || status.Status != "succeeded" || status.AuthorizeURL != "" {
		t.Fatal(status, err)
	}
	info, err = m.Inspect(ctx, "a")
	if err != nil || info.Status != "ready" || info.WorkspaceID != "workspace-one" || len(info.Workspaces) != 1 {
		t.Fatalf("after login: %+v, %v", info, err)
	}
	if err = m.SetWorkspace(ctx, "a", "not-a-member"); err == nil {
		t.Fatal("unlisted workspace accepted")
	}
	if err = m.SetWorkspace(ctx, "a", "workspace-one"); err != nil {
		t.Fatal(err)
	}
	info, err = m.Inspect(ctx, "a")
	if err != nil || info.Status != "ready" || info.Email != "tester@example.org" || info.WorkspaceID != "workspace-one" || info.Credits == nil || *info.Credits != 0 {
		t.Fatalf("selected account: %+v, %v", info, err)
	}
	b, _ := json.Marshal(info)
	if strings.Contains(string(b), "test-only-secret") {
		t.Fatal("worker exposed a private field")
	}
	// A canceled reauthorization preserves the previously approved MCP account.
	again, err := m.StartLogin(ctx, "a")
	if err != nil || again.Status != "awaiting_authorization" {
		t.Fatal(again, err)
	}
	if err := m.CancelLogin(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	status, err = m.LoginStatus(ctx, "a")
	if err != nil || status.Status != "canceled" || status.AuthorizeURL != "" {
		t.Fatal(status, err)
	}
	for _, want := range []string{"a/succeeded", "a/canceled"} {
		select {
		case got := <-completions:
			if got != want {
				t.Fatalf("account login event = %q, want %q", got, want)
			}
		default:
			t.Fatalf("missing account login event %q", want)
		}
	}
	callback("localhost:8766", state, 400)
	info, err = m.Inspect(ctx, "a")
	if err != nil || info.Status != "ready" || info.WorkspaceID != "workspace-one" {
		t.Fatalf("cancel altered existing account: %+v, %v", info, err)
	}
	_, _, err = db.Reserve(ctx, Job{ID: "video-active", OwnerID: "owner", Model: "seedance1_5", Size: "1280x720", Seconds: "4"}, "", "hash", []string{"a"}, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.StartLogin(ctx, "a"); err == nil {
		t.Fatal("re-authentication accepted while job was active")
	}
	if err = m.SetWorkspace(ctx, "a", "workspace-one"); err == nil {
		t.Fatal("workspace changed while job was active")
	}
}
