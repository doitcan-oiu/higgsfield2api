package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"higgsfield2api/backend/internal/workerlogin"
)

const (
	mcpIssuer         = "https://higgsfield.ai/_clerk"
	mcpOAuthBase      = "https://mcp.higgsfield.ai/oauth2"
	mcpAuthorizeURL   = mcpOAuthBase + "/authorize"
	mcpTokenURL       = mcpOAuthBase + "/token"
	mcpRegisterURL    = mcpOAuthBase + "/register"
	mcpLegacyTokenURL = mcpIssuer + "/oauth/token"
	mcpScopes         = "openid email offline_access"
	mcpOAuthProvider  = "oauth2"
	mcpCIMDProvider   = "clerk_cimd"
	mcpDesktopClient  = "https://claude.ai/oauth/claude-code-client-metadata"
	mcpClerkAuthorize = mcpIssuer + "/oauth/authorize"
)

type mcpOAuthClient struct {
	ID       string `json:"client_id"`
	Secret   string `json:"client_secret,omitempty"`
	Method   string `json:"token_endpoint_auth_method"`
	Provider string `json:"provider,omitempty"`
}

type mcpTokens struct {
	ClientID string `json:"client_id"`
	Access   string `json:"access_token"`
	Refresh  string `json:"refresh_token,omitempty"`
	Expiry   int64  `json:"expires_at,omitempty"`
	Email    string `json:"email,omitempty"`
	Name     string `json:"name,omitempty"`
	// Keep the active client with its tokens so a canceled reauthorization
	// cannot replace the client needed to refresh an existing account.
	Client *mcpOAuthClient `json:"oauth_client,omitempty"`
}

type mcpPendingLogin struct {
	client          mcpOAuthClient
	state, verifier string
	proxyURL        string
	stop            context.CancelFunc
}

// Each worker owns a single instance and a private account directory. The PKCE
// verifier exists only for the pending login. Only an exchanged MCP token can
// replace the last successful authorization, never a CLI credential.
type mcpAuth struct {
	identity   atomic.Uint64 // successful identity replacements within this worker's lifetime
	dir        string
	httpClient func(context.Context) (*http.Client, error)

	mu      sync.Mutex
	info    loginInfo
	pending *mcpPendingLogin

	diskMu sync.Mutex
}

func newMCPAuth(a Account) *mcpAuth {
	return &mcpAuth{dir: filepath.Join(a.Home, ".config", "higgsfield-mcp"), httpClient: mcpHTTPClient}
}

func (a *mcpAuth) file(name string, out any) error {
	f, err := os.Open(filepath.Join(a.dir, name))
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 65537))
	if err != nil || len(data) > 65536 || json.Unmarshal(data, out) != nil {
		return &UpstreamError{Status: 500, Message: "账号 MCP 凭据文件无法读取"}
	}
	return nil
}

func (a *mcpAuth) save(name string, value any) error {
	if err := os.MkdirAll(a.dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(a.dir, ".oauth-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = json.NewEncoder(f).Encode(value); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(f.Name(), filepath.Join(a.dir, name)); err != nil {
		return err
	}
	dir, err := os.Open(a.dir)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func (a *mcpAuth) configured() bool {
	_, err := os.Stat(filepath.Join(a.dir, "credentials.json"))
	return err == nil
}

type mcpOAuthError struct {
	status int
	code   string
}

func (e *mcpOAuthError) Error() string { return "Higgsfield OAuth request was rejected" }

func (a *mcpAuth) request(ctx context.Context, method, endpoint, contentType string, body io.Reader, basic *mcpOAuthClient, dst any) error {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return err
	}
	if endpoint == mcpLegacyTokenURL {
		// The desktop client exchanges Clerk tokens with its browser headers.
		req.Header.Set("User-Agent", mcpUserAgent)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Origin", "https://higgsfield.ai")
		req.Header.Set("Referer", "https://higgsfield.ai/")
	} else {
		// Preserve the previous oauth2 transport for already-issued credentials.
		req.Header.Set("User-Agent", "")
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if basic != nil {
		req.SetBasicAuth(url.QueryEscape(basic.ID), url.QueryEscape(basic.Secret))
	}
	client, err := a.httpClient(ctx)
	if err != nil {
		return err
	}
	// In particular a 307/308 must never forward a refresh token to
	// another endpoint. All permitted OAuth endpoints are pinned below.
	direct := *client
	direct.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := direct.Do(req)
	if err != nil {
		return &UpstreamError{Status: 502, Message: "无法连接 Higgsfield MCP 授权服务，请检查网络或账号代理"}
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 65537))
	if err != nil || len(b) > 65536 {
		return &UpstreamError{Status: 502, Message: "无法读取 Higgsfield MCP 授权响应"}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var failure struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(b, &failure)
		return &mcpOAuthError{status: resp.StatusCode, code: failure.Error}
	}
	if json.Unmarshal(b, dst) != nil {
		return &UpstreamError{Status: 502, Message: "Higgsfield MCP 授权服务返回了无效响应"}
	}
	return nil
}

func (a *mcpAuth) registration(_ context.Context, create bool) (mcpOAuthClient, error) {
	id := os.Getenv("H2_MCP_CLIENT_ID")
	secret := os.Getenv("H2_MCP_CLIENT_SECRET")
	if create && id == "" {
		if secret != "" {
			return mcpOAuthClient{}, errors.New("H2_MCP_CLIENT_SECRET requires H2_MCP_CLIENT_ID")
		}
		id = mcpDesktopClient
	}
	if id != "" {
		c := mcpOAuthClient{ID: id, Method: "none", Secret: secret}
		if create {
			c.Provider = mcpOAuthProvider
			if strings.HasPrefix(id, "https://") {
				c.Provider = mcpCIMDProvider
			} else if strings.Contains(id, "://") {
				return c, errors.New("CIMD client metadata must use HTTPS")
			}
		}
		if c.Secret != "" {
			c.Method = "client_secret_basic"
		}
		if !validRegistration(c) {
			return c, errors.New("invalid configured MCP client registration")
		}
		return c, nil
	}
	var c mcpOAuthClient
	if err := a.file("client.json", &c); err == nil && validRegistration(c) {
		return c, nil
	}
	return c, errors.New("missing or invalid MCP client registration")
}

func validRegistration(c mcpOAuthClient) bool {
	if c.ID == "" || len(c.ID) > 2048 || strings.ContainsAny(c.ID, "\r\n\x00") || (c.Provider != "" && c.Provider != mcpOAuthProvider && c.Provider != mcpCIMDProvider) {
		return false
	}
	if c.Provider == mcpCIMDProvider {
		u, err := url.Parse(c.ID)
		return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.Fragment == "" && c.Method == "none" && c.Secret == ""
	}
	return c.Method == "none" || ((c.Method == "client_secret_basic" || c.Method == "client_secret_post") && c.Secret != "")
}

func oauthCallback(c mcpOAuthClient) string {
	if c.Provider == mcpCIMDProvider {
		return workerlogin.LoopbackCallbackURL
	}
	return workerlogin.CallbackURL
}

func (a *mcpAuth) statusLocked() loginInfo {
	if a.info.Status == "awaiting_authorization" && time.Now().Unix() >= a.info.ExpiresAt {
		a.pending = nil
		a.info = loginInfo{Status: "expired", Message: "授权链接已过期，请重新授权"}
	}
	if a.info.Status == "" {
		return loginInfo{Status: "idle"}
	}
	return a.info
}

func (a *mcpAuth) status() loginInfo {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.statusLocked()
}

func oauthRandom(size int) string {
	raw := make([]byte, size)
	rand.Read(raw)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func (a *mcpAuth) start(ctx context.Context) (loginInfo, error) {
	a.mu.Lock()
	if current := a.statusLocked(); current.Active() {
		a.mu.Unlock()
		return current, workerlogin.ErrBusy
	}
	setup, cancel := context.WithCancel(ctx)
	defer cancel()
	proxy, _ := ctx.Value(upstreamProxyKey{}).(string)
	p := &mcpPendingLogin{state: oauthRandom(32), verifier: oauthRandom(48), proxyURL: proxy, stop: cancel}
	a.pending = p
	a.info = loginInfo{Status: "starting", ExpiresAt: time.Now().Add(workerlogin.Lifetime).Unix()}
	a.mu.Unlock()

	c, err := a.registration(setup, true)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.pending != p {
		return a.statusLocked(), workerlogin.ErrState
	}
	if err != nil {
		a.pending = nil
		a.info = loginInfo{Status: "failed", Message: "无法启动官方 MCP 授权，请检查网络和客户端配置"}
		var upstream *UpstreamError
		if errors.As(err, &upstream) {
			return a.info, upstream
		}
		return a.info, &UpstreamError{Status: 502, Message: a.info.Message}
	}
	p.client = c
	p.stop = nil
	hash := sha256.Sum256([]byte(p.verifier))
	q := url.Values{"response_type": {"code"}, "client_id": {c.ID}, "redirect_uri": {oauthCallback(c)}, "scope": {mcpScopes},
		"state": {p.state}, "code_challenge": {base64.RawURLEncoding.EncodeToString(hash[:])}, "code_challenge_method": {"S256"}}
	endpoint := mcpAuthorizeURL
	if c.Provider == mcpCIMDProvider {
		endpoint = mcpClerkAuthorize
		q.Set("resource", mcpResource)
	} else {
		q.Set("prompt", "login")
		q.Set("max_age", "0")
	}
	a.info.Status = "awaiting_authorization"
	a.info.AuthorizeURL = endpoint + "?" + q.Encode()
	return a.info, nil
}

func (a *mcpAuth) cancel() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.pending != nil {
		if a.pending.stop != nil {
			a.pending.stop()
		}
		a.pending = nil
		a.info = loginInfo{Status: "canceled"}
	}
}

func (a *mcpAuth) exchange(ctx context.Context, c mcpOAuthClient, form url.Values) (mcpTokens, error) {
	endpoint := mcpTokenURL
	switch c.Provider {
	case mcpCIMDProvider:
		endpoint = mcpLegacyTokenURL
		if form.Get("grant_type") == "authorization_code" {
			form.Set("resource", mcpResource)
		}
	case "":
		// Accounts authorized before the EXE-compatible flow still refresh
		// against the issuer that created their credentials.
		endpoint = mcpLegacyTokenURL
		form.Set("resource", mcpResource)
	case mcpOAuthProvider:
	default:
		return mcpTokens{}, errors.New("unsupported OAuth provider")
	}
	var basic *mcpOAuthClient
	if c.Method == "client_secret_basic" {
		basic = &c
	} else {
		form.Set("client_id", c.ID)
		if c.Method == "client_secret_post" {
			form.Set("client_secret", c.Secret)
		}
	}
	var reply struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
		IDToken string `json:"id_token"`
		Type    string `json:"token_type"`
		Expires *int64 `json:"expires_in"`
	}
	err := a.request(ctx, http.MethodPost, endpoint, "application/x-www-form-urlencoded", strings.NewReader(form.Encode()), basic, &reply)
	if err != nil {
		return mcpTokens{}, err
	}
	expires := int64(86400)
	if reply.Expires != nil {
		expires = *reply.Expires
	}
	if (reply.Type != "" && !strings.EqualFold(reply.Type, "bearer")) || reply.Access == "" || strings.ContainsAny(reply.Access, " \t\r\n") || expires < 0 || expires > 10*365*24*3600 {
		return mcpTokens{}, errors.New("unsupported OAuth token response")
	}
	record := mcpTokens{ClientID: c.ID, Client: &c, Access: reply.Access, Refresh: reply.Refresh}
	record.Name, record.Email = mcpTokenProfile(reply.IDToken)
	if expires > 0 {
		record.Expiry = time.Now().Unix() + expires
	}
	return record, nil
}

func (a *mcpAuth) complete(ctx context.Context, r workerlogin.Reply) error {
	a.mu.Lock()
	p := a.pending
	if a.statusLocked().Status != "awaiting_authorization" || p == nil || !r.Valid() || subtle.ConstantTimeCompare([]byte(r.State), []byte(p.state)) != 1 {
		a.mu.Unlock()
		return workerlogin.ErrState
	}
	if r.Error != "" {
		a.pending = nil
		a.info = loginInfo{Status: "failed", Message: "本次授权未获同意"}
		a.mu.Unlock()
		return nil
	}
	ctx, cancel := context.WithCancel(context.WithValue(ctx, upstreamProxyKey{}, p.proxyURL))
	defer cancel()
	p.stop = cancel
	a.info = loginInfo{Status: "processing"}
	a.mu.Unlock()
	tokens, err := a.exchange(ctx, p.client, url.Values{"grant_type": {"authorization_code"}, "code": {r.Code}, "redirect_uri": {oauthCallback(p.client)}, "code_verifier": {p.verifier}})
	a.diskMu.Lock()
	defer a.diskMu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	if p != a.pending {
		return workerlogin.ErrState
	}
	a.pending = nil
	if err == nil {
		err = a.save("credentials.json", tokens)
	}
	if err != nil {
		a.info = loginInfo{Status: "failed", Message: "未能完成 MCP 令牌交换或保存凭据，请重新授权"}
		return &UpstreamError{Status: 502, Message: a.info.Message}
	}
	a.identity.Add(1)
	a.info = loginInfo{Status: "succeeded"}
	return nil
}

func mcpLoginRequired() error { return &UpstreamError{Status: 503, Message: loginRequiredMessage} }

func (a *mcpAuth) token(ctx context.Context) (string, error) {
	a.diskMu.Lock()
	defer a.diskMu.Unlock()
	var v mcpTokens
	if err := a.file("credentials.json", &v); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", mcpLoginRequired()
		}
		return "", err
	}
	if v.Access != "" && (v.Expiry == 0 || time.Now().Add(20*time.Second).Unix() < v.Expiry) {
		return v.Access, nil
	}
	if v.Refresh == "" {
		if v.Access != "" && time.Now().Unix() < v.Expiry {
			return v.Access, nil
		}
		return "", mcpLoginRequired()
	}
	var client mcpOAuthClient
	var err error
	if v.Client != nil {
		client = *v.Client
	} else {
		client, err = a.registration(ctx, false)
	}
	if err != nil || !validRegistration(client) || v.ClientID != client.ID {
		return "", mcpLoginRequired()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	// The provider can rotate a refresh token. Finish persisting its replacement
	// even if the API caller disconnects after the exchange started.
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	out, err := a.exchange(refreshCtx, client, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {v.Refresh}})
	if err != nil {
		var denied *mcpOAuthError
		if errors.As(err, &denied) && denied.code == "invalid_grant" {
			_ = os.Remove(filepath.Join(a.dir, "credentials.json"))
			return "", mcpLoginRequired()
		}
		return "", &UpstreamError{Status: 502, Message: "MCP 令牌刷新暂时失败，请检查账号代理或稍后重试"}
	}
	if out.Refresh == "" {
		out.Refresh = v.Refresh
	}
	// Refresh responses may omit identity claims. Keep the profile from the
	// successful login; a new authorization always starts with a fresh record.
	if out.Email == "" {
		out.Email = v.Email
	}
	if out.Name == "" {
		out.Name = v.Name
	}
	if err := a.save("credentials.json", out); err != nil {
		return "", err
	}
	return out.Access, nil
}

func (a *mcpAuth) invalidate(token string) {
	a.diskMu.Lock()
	defer a.diskMu.Unlock()
	var v mcpTokens
	if err := a.file("credentials.json", &v); err == nil && v.Access == token {
		v.Access = ""
		v.Expiry = 1
		_ = a.save("credentials.json", v)
	}
}
