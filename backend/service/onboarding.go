package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"time"

	"higgsfield2api/backend/internal/workerlogin"
)

type onboardingResult struct {
	ID    string    `json:"id"`
	Login loginInfo `json:"login"`
}

type initialUpstreamProxy struct {
	Mode string
	URL  string
}

func (p *initialUpstreamProxy) validate() error {
	switch p.Mode {
	case "global", "direct":
		if p.URL == "" {
			return nil
		}
	case "private":
		u, err := parseUpstreamProxy(p.URL)
		if err == nil {
			p.URL = u.String()
			return nil
		}
	}
	return &UpstreamError{Status: 400, Message: "请选择有效的代理模式，私有代理需要填写代理地址"}
}

func (c *console) beginOnboarding(ctx context.Context, proxy initialUpstreamProxy) (onboardingResult, error) {
	if !c.adding.TryLock() {
		return onboardingResult{}, &UpstreamError{Status: 409, Message: "正在生成授权链接，请稍候"}
	}
	defer c.adding.Unlock()
	// The pool serializes account authorization. A repeated click or page reload
	// can resume the existing flow without provisioning a second account.
	pending, err := c.onboardingIDs(ctx, false)
	if err != nil {
		return onboardingResult{}, err
	}
	for _, id := range pending {
		login, err := c.accounts.LoginStatus(ctx, id)
		if err == nil && login.Active() {
			saved, err := readUpstreamProxy(ctx, c.g.store.db, id)
			if err != nil {
				return onboardingResult{}, err
			}
			if saved.Mode != proxy.Mode || saved.URL != proxy.URL {
				return onboardingResult{}, &UpstreamError{Status: 409, Message: "已有账号使用其他代理设置进行授权，请先完成或取消该授权"}
			}
			if login.AuthorizeURL == "" {
				return onboardingResult{}, &UpstreamError{Status: 409, Message: "已有账号正在授权，请先完成或取消该授权"}
			}
			return onboardingResult{id, login}, nil
		}
	}
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return onboardingResult{}, err
	}
	id := "hf-" + hex.EncodeToString(suffix[:])
	if err := c.g.registerOnboarding(ctx, id, time.Now().Add(workerlogin.Lifetime+2*time.Minute).Unix(), proxy); err != nil {
		return onboardingResult{}, err
	}
	login, err := c.accounts.StartLogin(ctx, id)
	if err != nil || !login.Active() || login.AuthorizeURL == "" {
		// A worker may have accepted the request before its response failed.
		// Cancel only this newly provisioned account and retry cleanup on restart.
		clean, cancel := context.WithTimeout(c.accounts.ctx, 5*time.Second)
		defer cancel()
		_, _ = c.g.store.db.ExecContext(clean, "UPDATE onboarding_accounts SET expires_at=0 WHERE id=?", id)
		if cancelErr := c.accounts.CancelLogin(clean, id); cancelErr == nil {
			c.settleOnboarding(clean, id, false)
		}
		if err == nil {
			err = &UpstreamError{Status: 502, Message: "官方授权未能启动，请重试"}
		}
		return onboardingResult{}, err
	}
	c.audit(ctx, "info", "account.login_started", "已生成官方授权链接，等待登录账号", id, "")
	return onboardingResult{id, login}, nil
}

func (c *console) onboardingIDs(ctx context.Context, expiredOnly bool) ([]string, error) {
	query := "SELECT id FROM onboarding_accounts"
	var args []any
	if expiredOnly {
		query += " WHERE expires_at<=?"
		args = append(args, time.Now().Unix())
	}
	rows, err := c.g.store.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		result = append(result, id)
	}
	return result, rows.Err()
}

func (c *console) clearOnboarding(ctx context.Context, id string) error {
	_, err := c.g.store.db.ExecContext(ctx, "DELETE FROM onboarding_accounts WHERE id=?", id)
	return err
}

// Only an unfinished one-click addition can be automatically discarded.
// Reauthorizations and accounts which already have credentials are retained.
func (c *console) settleOnboarding(ctx context.Context, id string, signedIn bool) {
	var pending bool
	if err := c.g.store.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM onboarding_accounts WHERE id=?)", id).Scan(&pending); err != nil || !pending {
		return
	}
	if signedIn || !c.g.isManaged(id) {
		_ = c.clearOnboarding(ctx, id)
		return
	}
	info, err := c.g.refreshReadiness(ctx, id)
	if err != nil {
		return
	}
	if info.Configured || info.Status == "ready" || info.Status == "workspace_required" {
		_ = c.clearOnboarding(ctx, id)
		return
	}
	if info.Status == "login_required" {
		if err := c.g.deleteAccount(ctx, id); err == nil {
			_ = c.clearOnboarding(ctx, id)
		}
	}
}

func (c *console) recoverOnboarding() {
	ctx := c.accounts.ctx
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		ids, err := c.onboardingIDs(ctx, true)
		if err == nil {
			for _, id := range ids {
				// Including the lease grace period prevents cleanup of a still
				// pending OAuth flow when the gateway restarts.
				c.settleOnboarding(ctx, id, false)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (c *console) removeAccount(ctx context.Context, id string) error {
	if !identifier.MatchString(id) {
		return &UpstreamError{Status: 404, Message: "未找到此账号"}
	}
	if err := c.g.removeManagedAccount(ctx, id, true); err != nil {
		return err
	}
	return c.clearOnboarding(ctx, id)
}

func (c *console) onboardingRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /admin/api/accounts/onboard", func(w http.ResponseWriter, r *http.Request) {
		input := struct {
			Proxy proxyChange `json:"proxy"`
		}{Proxy: proxyChange{Mode: "global"}}
		if r.ContentLength != 0 && decodeJSON(http.MaxBytesReader(w, r.Body, 8192), &input) != nil {
			apiError(w, 400, "invalid_request", "无效的添加账号请求")
			return
		}
		replacement, err := input.Proxy.replacement()
		if err != nil {
			c.respond(w, nil, err)
			return
		}
		proxy := initialUpstreamProxy{Mode: input.Proxy.Mode}
		if replacement != nil {
			proxy.URL = *replacement
		}
		if err := proxy.validate(); err != nil {
			c.respond(w, nil, err)
			return
		}
		result, err := c.beginOnboarding(r.Context(), proxy)
		if err != nil {
			c.respond(w, nil, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusCreated, result)
	})
	mux.HandleFunc("DELETE /admin/api/accounts/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		err := c.removeAccount(r.Context(), id)
		if errors.Is(err, ErrAccountBusy) {
			apiError(w, 409, "account_busy", "此账号还有在途任务，请在完成后删除")
			return
		}
		if err == nil {
			c.audit(r.Context(), "info", "account.removed", "已移除账号及本地登录凭据", id, "")
		}
		c.respond(w, map[string]bool{"ok": err == nil}, err)
	})
}
