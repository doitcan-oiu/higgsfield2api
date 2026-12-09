package service

import (
	"context"
	"database/sql"
	"errors"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

// The empty scope represents the global setting. An account without a row inherits it.
type upstreamProxySetting struct {
	Mode     string
	URL      string // contains credentials; never serialize or log this structure
	Revision int64
}

type proxySettingView struct {
	Mode           string         `json:"mode"`
	Configured     bool           `json:"configured"`
	Address        string         `json:"address"`
	Revision       int64          `json:"revision"`
	Connection     *proxyEndpoint `json:"connection,omitempty"`
	HasCredentials bool           `json:"has_credentials"`
}

var errProxyAddress = &UpstreamError{Status: 400, Message: "请输入有效的 HTTP、HTTPS、SOCKS5 或 SOCKS5H 代理地址，可包含用户名和密码"}

type proxyEndpoint struct {
	Protocol string `json:"protocol"`
	Host     string `json:"host"`
	Port     string `json:"port"`
}

// Only proxyEndpoint is returned to the console. These two types are write-only.
type proxyConnection struct {
	proxyEndpoint
	Username string `json:"username"`
	Password string `json:"password"`
}

type proxyChange struct {
	Mode       string           `json:"mode"`
	URL        *string          `json:"url"` // legacy clients
	Connection *proxyConnection `json:"connection"`
}

func (p proxyChange) replacement() (*string, error) {
	c := p.Connection
	if c == nil {
		return p.URL, nil
	}
	if p.URL != nil || p.Mode != "private" {
		return nil, &UpstreamError{Status: 400, Message: "代理设置包含冲突的模式或地址"}
	}
	protocol := strings.ToLower(c.Protocol)
	if !isProxyProtocol(protocol) {
		return nil, errProxyAddress
	}
	host := strings.TrimSpace(c.Host)
	if host == "" || strings.ContainsAny(host, "/\\?#@") || strings.IndexFunc(host, unicode.IsSpace) >= 0 || strings.IndexFunc(host, unicode.IsControl) >= 0 {
		return nil, errProxyAddress
	}
	if strings.ContainsAny(host, "[]:") {
		// Brackets are optional in the host field but required on the wire.
		if inner, ok := strings.CutPrefix(host, "["); ok {
			host, ok = strings.CutSuffix(inner, "]")
			if !ok {
				return nil, errProxyAddress
			}
		}
		ip, err := netip.ParseAddr(host)
		if err != nil || !ip.Is6() || strings.ContainsAny(host, "[]") {
			return nil, errProxyAddress
		}
		host = "[" + host + "]"
	} else if strings.Contains(host, "%") {
		return nil, errProxyAddress
	}
	if port := strings.TrimSpace(c.Port); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return nil, errProxyAddress
		}
		host += ":" + port
	}
	u := url.URL{Scheme: protocol, Host: host}
	if c.Password != "" {
		u.User = url.UserPassword(c.Username, c.Password)
	} else if c.Username != "" {
		u.User = url.User(c.Username)
	}
	raw := u.String()
	// The same parser validates the saved and effective runtime URLs.
	if _, err := parseUpstreamProxy(raw); err != nil {
		return nil, err
	}
	return &raw, nil
}

func isProxyProtocol(s string) bool {
	switch s {
	case "http", "https", "socks5", "socks5h":
		return true
	}
	return false
}

func parseUpstreamProxy(raw string) (*url.URL, error) {
	if len(raw) > 4096 || strings.IndexFunc(raw, unicode.IsSpace) >= 0 || strings.Contains(raw, "#") {
		return nil, errProxyAddress
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.RawQuery != "" || u.ForceQuery || (u.EscapedPath() != "" && u.EscapedPath() != "/") {
		return nil, errProxyAddress
	}
	if !isProxyProtocol(u.Scheme) {
		return nil, errProxyAddress
	}
	host := u.Hostname()
	if strings.HasPrefix(u.Host, "[") {
		if ip, err := netip.ParseAddr(host); err != nil || !ip.Is6() {
			return nil, errProxyAddress
		}
	} else if strings.ContainsAny(host, ":[]") {
		return nil, errProxyAddress
	}
	if strings.HasSuffix(u.Host, ":") {
		return nil, errProxyAddress
	}
	if port := u.Port(); port != "" {
		p, err := strconv.ParseUint(port, 10, 16)
		if err != nil || p == 0 {
			return nil, errProxyAddress
		}
	}
	if u.User != nil {
		password, _ := u.User.Password()
		if strings.IndexFunc(u.User.Username()+password, unicode.IsControl) >= 0 {
			return nil, errProxyAddress
		}
	}
	u.Path, u.RawPath = "", ""
	return u, nil
}

func (v upstreamProxySetting) view() (proxySettingView, error) {
	out := proxySettingView{Mode: v.Mode, Revision: v.Revision}
	if v.Mode == "private" {
		u, err := parseUpstreamProxy(v.URL)
		if err != nil {
			return out, errors.New("invalid stored upstream proxy configuration")
		}
		out.Connection = &proxyEndpoint{Protocol: u.Scheme, Host: u.Hostname(), Port: u.Port()}
		out.HasCredentials = u.User != nil
		u.User = nil
		out.Address, out.Configured = u.String(), true
	}
	return out, nil
}

func readUpstreamProxy(ctx context.Context, q policyReader, scope string) (upstreamProxySetting, error) {
	var v upstreamProxySetting
	err := q.QueryRowContext(ctx, "SELECT mode,url,revision FROM cli_proxy_settings WHERE scope=?", scope).
		Scan(&v.Mode, &v.URL, &v.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		v.Mode = "global"
		if scope == "" {
			v.Mode = "direct"
		}
		return v, nil
	}
	return v, err
}

// This is one SQLite snapshot and at most two primary-key lookups per worker request.
// A stored empty URL in direct mode overrides even an authenticated global proxy.
func (s *Store) effectiveUpstreamProxy(ctx context.Context, id string) (string, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(
		(SELECT url FROM cli_proxy_settings WHERE scope=? AND mode<>'global'),
		(SELECT url FROM cli_proxy_settings WHERE scope=''), '')`, id).Scan(&raw)
	return raw, err
}

func setUpstreamProxy(ctx context.Context, tx *sql.Tx, scope, mode, raw string) error {
	switch mode {
	case "private":
		u, err := parseUpstreamProxy(raw)
		if err != nil {
			return err
		}
		raw = u.String()
	case "global", "direct":
		if (scope == "" && mode == "global") || raw != "" {
			return &UpstreamError{Status: 400, Message: "所选代理模式与地址不匹配"}
		}
	default:
		return &UpstreamError{Status: 400, Message: "请选择有效的代理模式"}
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO cli_proxy_settings(scope,mode,url,revision) VALUES(?,?,?,1)
		ON CONFLICT(scope) DO UPDATE SET mode=excluded.mode,url=excluded.url,revision=cli_proxy_settings.revision+1`, scope, mode, raw)
	return err
}

func (s *Store) saveUpstreamProxy(ctx context.Context, scope, mode string, replacement *string, revision int64) (proxySettingView, error) {
	var view proxySettingView
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return view, err
	}
	defer tx.Rollback()
	// Account existence was checked at the API boundary. Recheck retirement under
	// the write lock so a concurrent update cannot recreate a deleted account's secret.
	var retired bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM managed_accounts WHERE id=? AND state<>'active')", scope).Scan(&retired); err != nil {
		return view, err
	}
	if retired {
		return view, &UpstreamError{Status: 404, Message: "未找到此账号"}
	}
	current, err := readUpstreamProxy(ctx, tx, scope)
	if err != nil {
		return view, err
	}
	if current.Revision != revision {
		return view, ErrRevisionConflict
	}
	raw := ""
	if replacement != nil {
		raw = *replacement
	} else if mode == "private" {
		raw = current.URL
	}
	if err := setUpstreamProxy(ctx, tx, scope, mode, raw); err != nil {
		return view, err
	}
	updated, err := readUpstreamProxy(ctx, tx, scope)
	if err != nil {
		return view, err
	}
	view, err = updated.view()
	if err != nil {
		return view, err
	}
	return view, tx.Commit()
}
