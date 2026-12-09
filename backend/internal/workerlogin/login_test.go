package workerlogin

import (
	"net/url"
	"strings"
	"testing"
)

func testAuthorizationURL(legacy bool) *url.URL {
	u := &url.URL{Scheme: "https", Host: "mcp.higgsfield.ai", Path: "/oauth2/authorize"}
	q := url.Values{
		"response_type": {"code"}, "client_id": {"registered-test-client"},
		"redirect_uri": {CallbackURL}, "state": {"random-state-for-test"},
		"code_challenge": {"test-pkce-challenge"}, "code_challenge_method": {"S256"},
		"scope": {"openid email offline_access"},
	}
	if legacy {
		u.Host, u.Path = "higgsfield.ai", "/_clerk/oauth/authorize"
		q.Set("resource", "https://mcp.higgsfield.ai/mcp")
	} else {
		q.Set("prompt", "login")
		q.Set("max_age", "0")
	}
	u.RawQuery = q.Encode()
	return u
}

func TestAuthorizationStateAcceptsCurrentAndLegacyLinks(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		u := testAuthorizationURL(legacy)
		t.Run(u.Host, func(t *testing.T) {
			state, err := AuthorizationState(u.String())
			if err != nil || state != "random-state-for-test" {
				t.Fatalf("valid authorization link rejected: state=%q, error=%v", state, err)
			}
		})
	}
	u := testAuthorizationURL(false)
	q := u.Query()
	q.Set("resource", "https://mcp.higgsfield.ai/mcp")
	u.RawQuery = q.Encode()
	if _, err := AuthorizationState(u.String()); err != nil {
		t.Fatalf("current authorization link with correct optional resource rejected: %v", err)
	}
}

func TestAuthorizationStateAcceptsCIMDLoopback(t *testing.T) {
	u := testAuthorizationURL(true)
	q := u.Query()
	q.Set("client_id", "https://claude.ai/oauth/claude-code-client-metadata")
	q.Set("redirect_uri", LoopbackCallbackURL)
	u.RawQuery = q.Encode()
	if _, err := AuthorizationState(u.String()); err != nil {
		t.Fatalf("CIMD loopback authorization rejected: %v", err)
	}
	for _, callback := range []string{
		"http://127.0.0.1:53682/callback",
		"http://127.0.0.1:8766/other",
		"http://127.0.0.1.attacker.example:8766/callback",
		"http://127.0.0.1:8766/callback?redirect=https://attacker.example",
	} {
		q.Set("redirect_uri", callback)
		u.RawQuery = q.Encode()
		if _, err := AuthorizationState(u.String()); err == nil {
			t.Fatalf("unexpected callback accepted: %q", callback)
		}
	}
}

func TestAuthorizationStateRejectsInvalidLinks(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		base := testAuthorizationURL(legacy)
		t.Run(base.Host, func(t *testing.T) {
			for _, tc := range []struct {
				name   string
				modify func(*url.URL)
			}{
				{"scheme", func(u *url.URL) { u.Scheme = "http" }},
				{"host", func(u *url.URL) { u.Host = "attacker.example" }},
				{"port", func(u *url.URL) { u.Host += ":8443" }},
				{"path", func(u *url.URL) { u.Path += "/other" }},
				{"userinfo", func(u *url.URL) { u.User = url.User("user") }},
				{"fragment", func(u *url.URL) { u.Fragment = "state" }},
				{"malformed-query", func(u *url.URL) { u.RawQuery += "&state=%ZZ" }},
			} {
				t.Run(tc.name, func(t *testing.T) {
					u := *base
					tc.modify(&u)
					if _, err := AuthorizationState(u.String()); err == nil {
						t.Fatal("invalid authorization endpoint accepted")
					}
				})
			}
			type invalidQuery struct {
				name, key string
				values    []string
			}
			invalidQueries := []invalidQuery{
				{"wrong-callback", "redirect_uri", []string{"http://localhost:8765/callback"}},
				{"duplicate-callback", "redirect_uri", []string{CallbackURL, CallbackURL}},
				{"missing-state", "state", nil},
				{"short-state", "state", []string{"higgs"}},
				{"long-state", "state", []string{strings.Repeat("x", 513)}},
				{"state-control-character", "state", []string{"random-state\nfor-test"}},
				{"duplicate-state", "state", []string{"random-state-for-test", "other-random-state"}},
				{"missing-challenge", "code_challenge", nil},
				{"empty-challenge", "code_challenge", []string{""}},
				{"duplicate-challenge", "code_challenge", []string{"one", "two"}},
				{"wrong-pkce-method", "code_challenge_method", []string{"plain"}},
				{"duplicate-pkce-method", "code_challenge_method", []string{"S256", "S256"}},
				{"wrong-response-type", "response_type", []string{"token"}},
				{"missing-client", "client_id", nil},
				{"wrong-resource", "resource", []string{"https://attacker.example/mcp"}},
				{"empty-resource", "resource", []string{""}},
				{"duplicate-resource", "resource", []string{"https://mcp.higgsfield.ai/mcp", "https://mcp.higgsfield.ai/mcp"}},
			}
			if legacy {
				invalidQueries = append(invalidQueries, invalidQuery{"missing-resource", "resource", nil})
			} else {
				invalidQueries = append(invalidQueries,
					invalidQuery{"missing-prompt", "prompt", nil},
					invalidQuery{"wrong-prompt", "prompt", []string{"none"}},
					invalidQuery{"wrong-max-age", "max_age", []string{"3600"}},
					invalidQuery{"duplicate-max-age", "max_age", []string{"0", "0"}},
				)
			}
			for _, tc := range invalidQueries {
				t.Run(tc.name, func(t *testing.T) {
					u := *base
					q := u.Query()
					q[tc.key] = tc.values
					u.RawQuery = q.Encode()
					if _, err := AuthorizationState(u.String()); err == nil {
						t.Fatal("invalid authorization parameters accepted")
					}
				})
			}
		})
	}
}
