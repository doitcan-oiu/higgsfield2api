package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"higgsfield2api/backend/internal/workerlogin"
)

func profileToken(payload string) string {
	return "eyJhbGciOiJSUzI1NiJ9." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".test-signature"
}

func TestMCPTokenDisplayProfile(t *testing.T) {
	for _, tc := range []struct {
		name, token, wantName, wantEmail string
	}{
		{"name and email", profileToken(`{"name":" Example User ","email":" user@example.test "}`), "Example User", "user@example.test"},
		{"given and family name", profileToken(`{"given_name":" Example ","family_name":" User ","email":"user@example.test"}`), "Example User", "user@example.test"},
		{"email only", profileToken(`{"sub":"user-123","email":"user@example.test"}`), "", "user@example.test"},
		{"absent", "", "", ""},
		{"invalid JWT", "not-a-token", "", ""},
		{"invalid encoding", "header.!!!.signature", "", ""},
		{"invalid claims", profileToken(`{"email":42}`), "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name, email := mcpTokenProfile(tc.token)
			if name != tc.wantName || email != tc.wantEmail {
				t.Fatalf("profile=(%q,%q), want=(%q,%q)", name, email, tc.wantName, tc.wantEmail)
			}
		})
	}
}

func TestMCPOAuthProfileSurvivesRefreshButNotReplacement(t *testing.T) {
	t.Setenv("H2_MCP_CLIENT_ID", "")
	t.Setenv("H2_MCP_CLIENT_SECRET", "")
	ctx := context.Background()
	account := Account{Home: t.TempDir()}
	a := newMCPAuth(account)
	identity := profileToken(`{"name":"Example User","email":"user@example.test"}`)
	refreshes := 0
	client := func(context.Context) (*http.Client, error) {
		return &http.Client{Transport: authTransport(func(r *http.Request) (*http.Response, error) {
			if err := r.ParseForm(); err != nil {
				t.Fatal(err)
			}
			body := map[string]any{"access_token": "test-access", "refresh_token": "test-refresh", "expires_in": 3600}
			if r.Form.Get("grant_type") == "authorization_code" {
				body["id_token"] = identity
			} else {
				refreshes++ // Providers can omit id_token when rotating access tokens.
			}
			data, _ := json.Marshal(body)
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(data)))}, nil
		})}, nil
	}
	a.httpClient = client
	login := func() {
		t.Helper()
		flow, err := a.start(ctx)
		if err != nil {
			t.Fatal(err)
		}
		state, err := workerlogin.AuthorizationState(flow.AuthorizeURL)
		if err != nil {
			t.Fatal(err)
		}
		if err := a.complete(ctx, workerlogin.Reply{State: state, Code: "test-code"}); err != nil {
			t.Fatal(err)
		}
	}
	login()
	a = newMCPAuth(account)
	a.httpClient = client
	if name, email := a.profile(); name != "Example User" || email != "user@example.test" {
		t.Fatalf("profile was not persisted: %q %q", name, email)
	}
	a.invalidate("test-access")
	if _, err := a.token(ctx); err != nil || refreshes != 1 {
		t.Fatalf("refresh failed: count=%d error=%v", refreshes, err)
	}
	if name, email := a.profile(); name != "Example User" || email != "user@example.test" {
		t.Fatalf("refresh erased profile: %q %q", name, email)
	}
	identity = ""
	login()
	if name, email := a.profile(); name != "" || email != "" {
		t.Fatalf("new authorization inherited previous identity: %q %q", name, email)
	}
}

func TestMCPInspectionUsesOAuthProfileFallback(t *testing.T) {
	for _, tc := range []struct {
		name, workspace, balance, wantEmail, wantStatus string
	}{
		{"OAuth fallback", `{"id":"workspace-1","is_selected":true}`, `{"credits":0}`, "user@example.test", "ready"},
		{"workspace email", `{"id":"workspace-1","is_selected":true,"email":"workspace@example.test"}`, `{"credits":0}`, "workspace@example.test", "ready"},
		{"balance email", `{"id":"workspace-1","is_selected":true,"email":"workspace@example.test"}`, `{"credits":0,"email":"balance@example.test"}`, "balance@example.test", "ready"},
		{"no workspace yet", "", "", "user@example.test", "workspace_required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, f := mcpFixture(t, "Free", "object")
			if err := e.auth.save("credentials.json", mcpTokens{Name: "Example User", Email: "user@example.test"}); err != nil {
				t.Fatal(err)
			}
			f.answers["list_workspaces"] = []string{`{"workspaces":[` + tc.workspace + `]}`}
			f.answers["balance"] = []string{tc.balance}
			info, err := e.inspect(context.Background())
			if err != nil || info.Name != "Example User" || info.Email != tc.wantEmail || info.Status != tc.wantStatus {
				t.Fatalf("account=%+v error=%v", info, err)
			}
		})
	}
}
