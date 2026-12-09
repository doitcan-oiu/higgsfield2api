package service

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"higgsfield2api/backend/internal/workerlogin"
)

type authTransport func(*http.Request) (*http.Response, error)

func (f authTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type authFixture struct {
	t                             *testing.T
	mu                            sync.Mutex
	challenge                     string
	registered, grants, refreshes int
	clientID, authorizedClientID  string
	refreshToken                  string
}

func (f *authFixture) client(ctx context.Context) (*http.Client, error) {
	route, _ := ctx.Value(upstreamProxyKey{}).(string)
	handler := func(r *http.Request) (*http.Response, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		var body string
		clerk := r.URL.String() == mcpLegacyTokenURL
		if clerk {
			if r.Header.Get("Accept") != "application/json" || r.Header.Get("User-Agent") != mcpUserAgent || r.Header.Get("Origin") != "https://higgsfield.ai" || r.Header.Get("Referer") != "https://higgsfield.ai/" {
				f.t.Fatal("Clerk token request differs from the desktop headers")
			}
		} else if r.Header.Get("Accept") != "" {
			f.t.Fatal("unexpected OAuth Accept header")
		}
		if ua, ok := r.Header["User-Agent"]; !clerk && (!ok || len(ua) != 1 || ua[0] != "") {
			f.t.Fatal("OAuth request did not suppress the default User-Agent")
		}
		switch r.URL.String() {
		case "https://mcp.higgsfield.ai/oauth2/register":
			if r.Header.Get("Content-Type") != "application/json; charset=utf-8" {
				f.t.Fatal("incorrect registration content type")
			}
			var v struct {
				Name   string   `json:"client_name"`
				Method string   `json:"token_endpoint_auth_method"`
				URIs   []string `json:"redirect_uris"`
			}
			var fields map[string]json.RawMessage
			if json.NewDecoder(r.Body).Decode(&fields) != nil || len(fields) != 6 || fields["application_type"] != nil {
				f.t.Fatal("registration metadata differs from the reference client")
			}
			raw, _ := json.Marshal(fields)
			if r.Method != "POST" || json.Unmarshal(raw, &v) != nil || len(v.URIs) != 1 || v.URIs[0] != workerlogin.CallbackURL || v.Name != "claude" || v.Method != "none" {
				f.t.Fatal("incorrect dynamic registration")
			}
			f.registered++
			f.clientID = fmt.Sprintf("example-registered-client-%d", f.registered)
			body = fmt.Sprintf(`{"client_id":%q,"token_endpoint_auth_method":"none"}`, f.clientID)
		case "https://mcp.higgsfield.ai/oauth2/token", mcpLegacyTokenURL:
			if err := r.ParseForm(); err != nil {
				f.t.Fatal(err)
			}
			if (!clerk && r.Form.Has("resource")) || r.Header.Get("Authorization") != "" {
				f.t.Fatal("unexpected OAuth audience or authentication header")
			}
			switch r.Form.Get("grant_type") {
			case "authorization_code":
				wantFields := 5
				if clerk {
					wantFields = 6
				}
				if len(r.Form) != wantFields || r.Form.Get("client_id") != f.clientID || (clerk && r.Form.Get("resource") != mcpResource) {
					f.t.Fatal("incorrect authorization-code form")
				}
				if route != "http://auth-proxy.example.test:8080" || r.Form.Get("code") != "synthetic-grant" || r.Form.Get("redirect_uri") != oauthCallback(mcpOAuthClient{Provider: mcpCIMDProvider}) {
					f.t.Fatal("callback lost starting route or grant binding")
				}
				s := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
				verifier, err := base64.RawURLEncoding.DecodeString(r.Form.Get("code_verifier"))
				if err != nil || len(verifier) != 48 || base64.RawURLEncoding.EncodeToString(s[:]) != f.challenge {
					f.t.Fatal("PKCE mismatch")
				}
				f.grants++
				f.authorizedClientID = f.clientID
				f.refreshToken = "first-test-refresh"
				body = `{"access_token":"first-test-access","refresh_token":"first-test-refresh","expires_in":1200}`
			case "refresh_token":
				if len(r.Form) != 3 || r.Form.Get("client_id") != f.authorizedClientID {
					f.t.Fatal("refresh used a pending client's registration")
				}
				if route != "http://next-proxy.example.test:8080" || r.Form.Get("refresh_token") != f.refreshToken {
					f.t.Fatal("bad refresh")
				}
				f.refreshes++
				f.refreshToken = "next-test-refresh"
				body = `{"access_token":"next-test-access","refresh_token":"next-test-refresh","token_type":"bearer","expires_in":1200}`
			default:
				f.t.Fatal("unexpected OAuth grant")
			}
		default:
			f.t.Fatal("unexpected OAuth endpoint")
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	return &http.Client{Transport: authTransport(handler)}, nil
}

func TestMCPOAuthIsolatedLifecycle(t *testing.T) {
	t.Setenv("H2_MCP_CLIENT_ID", "")
	t.Setenv("H2_MCP_CLIENT_SECRET", "")
	ctx := context.Background()
	original := context.WithValue(ctx, upstreamProxyKey{}, "http://auth-proxy.example.test:8080")
	newRoute := context.WithValue(ctx, upstreamProxyKey{}, "http://next-proxy.example.test:8080")
	account := Account{ID: "one", Home: t.TempDir()}
	a := newMCPAuth(account)
	fixture := &authFixture{t: t, clientID: mcpDesktopClient}
	a.httpClient = fixture.client

	if _, err := a.token(ctx); err == nil {
		t.Fatal("unconfigured account has a token")
	}
	login, err := a.start(original)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(login.AuthorizeURL)
	if err != nil {
		t.Fatal(err)
	}
	state, err := workerlogin.AuthorizationState(login.AuthorizeURL)
	if err != nil || login.Status != "awaiting_authorization" || u.Scheme+"://"+u.Host+u.Path != mcpClerkAuthorize || u.Query().Get("resource") != mcpResource || u.Query().Get("client_id") != mcpDesktopClient || u.Query().Get("redirect_uri") != workerlogin.LoopbackCallbackURL || u.Query().Has("prompt") || u.Query().Has("max_age") {
		t.Fatal("invalid authorization link", err)
	}
	fixture.challenge = u.Query().Get("code_challenge")
	if err = a.complete(newRoute, workerlogin.Reply{State: "wrong-state-long-enough", Code: "synthetic-grant"}); !errors.Is(err, workerlogin.ErrState) {
		t.Fatal("wrong callback state accepted")
	}
	reply := workerlogin.Reply{State: state, Code: "synthetic-grant"}
	if err = a.complete(newRoute, reply); err != nil {
		t.Fatal(err)
	}
	if a.status().Status != "succeeded" || !a.configured() {
		t.Fatal("successful authorization was not persisted")
	}
	if err = a.complete(ctx, reply); !errors.Is(err, workerlogin.ErrState) {
		t.Fatal("replayed callback accepted")
	}
	if _, err = os.Stat(filepath.Join(account.Home, ".config", "higgsfield", "credentials.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("wrote into CLI namespace")
	}
	for _, name := range []string{"credentials.json"} {
		st, err := os.Stat(filepath.Join(a.dir, name))
		if err != nil || st.Mode().Perm() != 0600 {
			t.Fatal("file permissions", err)
		}
	}
	reopened := newMCPAuth(account)
	reopened.httpClient = fixture.client
	tok, err := reopened.token(newRoute)
	if err != nil || tok != "first-test-access" {
		t.Fatal("could not use original token after worker restart")
	}
	reopened.invalidate(tok)
	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tok, err := reopened.token(newRoute)
			if err != nil || tok != "next-test-access" {
				t.Error("refresh failed", err)
			}
		}()
	}
	wg.Wait()
	if fixture.refreshes != 1 {
		t.Fatal("duplicate refresh")
	}
	reopened.invalidate("first-test-access")
	if tok, err := reopened.token(newRoute); err != nil || tok != "next-test-access" || fixture.refreshes != 1 {
		t.Fatal("late rejection invalidated replacement credentials")
	}
	if _, err = reopened.start(original); err != nil {
		t.Fatal(err)
	}
	reopened.cancel()
	if reopened.status().Status != "canceled" || !reopened.configured() {
		t.Fatal("cancel lost previous authorization")
	}
	// A newly registered client must not replace the active token's client
	// until authorization has actually succeeded.
	reopened.invalidate("next-test-access")
	if tok, err := reopened.token(newRoute); err != nil || tok != "next-test-access" {
		t.Fatal("cancel broke the previous authorization", err)
	}
	login, err = reopened.start(original)
	if err != nil {
		t.Fatal(err)
	}
	state, err = workerlogin.AuthorizationState(login.AuthorizeURL)
	if err != nil {
		t.Fatal(err)
	}
	if err = reopened.complete(original, workerlogin.Reply{State: state, Error: "access_denied"}); err != nil || reopened.status().Status != "failed" {
		t.Fatal("denied callback", err)
	}
	if _, err = reopened.start(original); err != nil {
		t.Fatal(err)
	}
	reopened.info.ExpiresAt = time.Now().Add(-time.Second).Unix()
	if s := reopened.status(); s.Active() || s.AuthorizeURL != "" || s.Status != "expired" {
		t.Fatal("stale link reusable")
	}
	if fixture.registered != 0 || fixture.grants != 1 {
		t.Fatal("registration or authorization repeated")
	}
	other := newMCPAuth(Account{ID: "two", Home: t.TempDir()})
	if other.configured() {
		t.Fatal("MCP credentials crossed accounts")
	}
}

func TestMCPLegacyCredentialsRefreshAfterUpgrade(t *testing.T) {
	t.Setenv("H2_MCP_CLIENT_ID", "")
	t.Setenv("H2_MCP_CLIENT_SECRET", "")
	a := newMCPAuth(Account{ID: "legacy", Home: t.TempDir()})
	client := mcpOAuthClient{ID: "legacy-client", Method: "none"}
	if err := a.save("client.json", client); err != nil {
		t.Fatal(err)
	}
	if err := a.save("credentials.json", mcpTokens{ClientID: client.ID, Refresh: "legacy-refresh", Expiry: 1}); err != nil {
		t.Fatal(err)
	}
	a.httpClient = func(context.Context) (*http.Client, error) {
		return &http.Client{Transport: authTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() != "https://higgsfield.ai/_clerk/oauth/token" || r.ParseForm() != nil || r.Form.Get("resource") != mcpResource || r.Form.Get("client_id") != client.ID || r.Form.Get("refresh_token") != "legacy-refresh" {
				t.Fatal("legacy credentials were sent to a different OAuth provider")
			}
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"access_token":"legacy-renewed","token_type":"bearer","expires_in":1200}`))}, nil
		})}, nil
	}
	if token, err := a.token(context.Background()); err != nil || token != "legacy-renewed" {
		t.Fatal("legacy refresh failed", err)
	}
	var saved mcpTokens
	if err := a.file("credentials.json", &saved); err != nil || saved.Client == nil || saved.Client.Provider != "" || saved.Refresh != "legacy-refresh" {
		t.Fatal("legacy provider or refresh token was not preserved", err)
	}
}

func TestMCPOAuthReferenceTokenDefaults(t *testing.T) {
	a := newMCPAuth(Account{Home: t.TempDir()})
	a.httpClient = func(context.Context) (*http.Client, error) {
		return &http.Client{Transport: authTransport(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"access_token":"reference-access"}`))}, nil
		})}, nil
	}
	before := time.Now().Unix()
	tokens, err := a.exchange(context.Background(), mcpOAuthClient{ID: "reference-client", Method: "none", Provider: mcpOAuthProvider}, url.Values{"grant_type": {"authorization_code"}})
	if err != nil || tokens.Expiry < before+86400 || tokens.Expiry > time.Now().Unix()+86400 || tokens.Client == nil || tokens.Client.Provider != mcpOAuthProvider {
		t.Fatal("reference token response defaults were not preserved", err)
	}
}

func TestMCPRevokedGrantRequiresLogin(t *testing.T) {
	t.Setenv("H2_MCP_CLIENT_ID", "example-client")
	t.Setenv("H2_MCP_CLIENT_SECRET", "")
	engine := newMCPEngine(Account{ID: "one", Home: t.TempDir()})
	if err := engine.auth.save("credentials.json", mcpTokens{
		ClientID: "example-client", Access: "revoked-access", Refresh: "revoked-refresh",
	}); err != nil {
		t.Fatal(err)
	}
	denied := testRPC(t, func(w http.ResponseWriter, r *http.Request) {
		if bearer(r) != "revoked-access" {
			t.Error("unexpected attempted access token")
		}
		w.WriteHeader(http.StatusUnauthorized)
	})
	engine.rpc.(*mcpRPC).endpoint = denied.endpoint
	refreshes := 0
	engine.auth.httpClient = func(context.Context) (*http.Client, error) {
		return &http.Client{Transport: authTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() != mcpLegacyTokenURL || r.ParseForm() != nil || r.Form.Get("refresh_token") != "revoked-refresh" || r.Form.Get("resource") != mcpResource {
				t.Fatal("unexpected token exchange")
			}
			refreshes++
			return &http.Response{StatusCode: 400, Header: make(http.Header),
				Body: io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`))}, nil
		})}, nil
	}
	info, err := engine.inspect(context.Background())
	if err != nil || info.Status != "login_required" || refreshes != 1 || engine.auth.configured() {
		t.Fatalf("account status=%s refreshes=%d err=%v", info.Status, refreshes, err)
	}
}

func TestMCPStoredOAuth2SurvivesCIMDReauthorization(t *testing.T) {
	t.Setenv("H2_MCP_CLIENT_ID", "")
	t.Setenv("H2_MCP_CLIENT_SECRET", "")
	a := newMCPAuth(Account{ID: "upgrade", Home: t.TempDir()})
	old := mcpOAuthClient{ID: "existing-oauth2-client", Method: "none", Provider: mcpOAuthProvider}
	if err := a.save("credentials.json", mcpTokens{ClientID: old.ID, Client: &old, Refresh: "old-refresh", Expiry: 1}); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(a.dir, "credentials.json"))
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	a.httpClient = func(context.Context) (*http.Client, error) {
		return &http.Client{Transport: authTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.URL.String() != mcpTokenURL || r.ParseForm() != nil || len(r.Form) != 3 || r.Form.Get("client_id") != old.ID || r.Form.Get("refresh_token") != "old-refresh" || r.Form.Has("resource") || r.Header.Get("Accept") != "" || r.Header.Get("User-Agent") != "" {
				t.Fatal("existing oauth2 credential was migrated or changed before successful reauthorization")
			}
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"access_token":"renewed-old-oauth2","expires_in":1200}`))}, nil
		})}, nil
	}
	login, err := a.start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(login.AuthorizeURL)
	if u.Query().Get("client_id") != mcpDesktopClient || !strings.HasPrefix(login.AuthorizeURL, mcpClerkAuthorize+"?") || calls != 0 {
		t.Fatal("new authorization did not use local CIMD metadata selection without DCR")
	}
	a.cancel()
	after, err := os.ReadFile(filepath.Join(a.dir, "credentials.json"))
	if err != nil || string(after) != string(before) {
		t.Fatal("canceled CIMD authorization changed old credentials")
	}
	if token, err := a.token(context.Background()); err != nil || token != "renewed-old-oauth2" || calls != 1 {
		t.Fatal("old oauth2 refresh failed", err)
	}
	var stored mcpTokens
	if err := a.file("credentials.json", &stored); err != nil || stored.Client == nil || stored.Client.Provider != mcpOAuthProvider || stored.Client.ID != old.ID || stored.Refresh != "old-refresh" {
		t.Fatal("refresh lost the old provider binding", err)
	}
}

func TestMCPOAuthClientConfiguration(t *testing.T) {
	cases := []struct {
		name, id, secret, provider, method string
		invalid                            bool
	}{
		{name: "desktop default", provider: mcpCIMDProvider, method: "none"},
		{name: "custom metadata", id: "https://client.example.test/oauth-metadata", provider: mcpCIMDProvider, method: "none"},
		{name: "registered public client", id: "registered-app", provider: mcpOAuthProvider, method: "none"},
		{name: "registered confidential client", id: "registered-app", secret: "example-secret", provider: mcpOAuthProvider, method: "client_secret_basic"},
		{name: "orphan secret", secret: "example-secret", invalid: true},
		{name: "metadata is a public client", id: "https://client.example.test/oauth-metadata", secret: "example-secret", invalid: true},
		{name: "insecure metadata", id: "http://client.example.test/oauth-metadata", invalid: true},
		{name: "metadata with user info", id: "https://user:password@client.example.test/oauth-metadata", invalid: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("H2_MCP_CLIENT_ID", tc.id)
			t.Setenv("H2_MCP_CLIENT_SECRET", tc.secret)
			a := newMCPAuth(Account{Home: t.TempDir()})
			client, err := a.registration(context.Background(), true)
			if tc.invalid {
				if err == nil {
					t.Fatal("invalid client configuration accepted")
				}
				return
			}
			if err != nil || client.Provider != tc.provider || client.Method != tc.method {
				t.Fatal("incorrect client route", err)
			}
			login, err := a.start(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			u, err := url.Parse(login.AuthorizeURL)
			if err != nil || u.Query().Get("client_id") != client.ID || u.Query().Get("redirect_uri") != oauthCallback(client) {
				t.Fatal("client configuration not bound to authorization URL")
			}
			if tc.provider == mcpOAuthProvider && (u.Scheme+"://"+u.Host+u.Path != mcpAuthorizeURL || u.Query().Has("resource")) {
				t.Fatal("explicit registered client lost oauth2 behavior")
			}
		})
	}
}
