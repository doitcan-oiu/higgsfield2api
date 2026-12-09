package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"higgsfield2api/backend/adminrepo"
	"higgsfield2api/backend/adminsession"
)

type console struct {
	g        *gateway
	repo     *adminrepo.Repository
	accounts *accountManager
	adding   sync.Mutex
}

type configView struct {
	Revision        int64    `json:"revision"`
	PerAccount      int      `json:"max_active_per_account"`
	Global          int      `json:"max_active_total"`
	PollSeconds     int      `json:"poll_seconds"`
	PollParallelism int      `json:"poll_parallelism"`
	PollPerAccount  int      `json:"poll_per_account"`
	Disabled        []string `json:"disabled_accounts,omitempty"`
	Accounts        []string `json:"accounts,omitempty"`
}

func (c *console) settings(ctx context.Context) (configView, error) {
	p, err := c.g.store.Policy(ctx)
	return configView{Revision: p.Revision, PerAccount: p.PerAccount, Global: p.Global, PollSeconds: p.PollSeconds, PollParallelism: p.PollParallelism, PollPerAccount: p.PollPerAccount}, err
}
func (c *console) audit(ctx context.Context, level, event, message, account, job string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := c.repo.Record(ctx, level, event, message, account, job); err != nil {
		log.Printf("admin event %s: %v", event, err)
	}
}
func (g *gateway) pollWarning(ctx context.Context, j Job, err error) {
	if g.events == nil {
		return
	}
	msg := "上游状态查询暂时失败，将在原账号退避重试"
	var e *UpstreamError
	if errors.As(err, &e) {
		msg += fmt.Sprintf("（HTTP %d）", e.Status)
	}
	if err = g.events.Record(ctx, "warn", "poll.retry", msg, j.AccountID, j.ID); err != nil && ctx.Err() == nil {
		log.Printf("record poll warning: %v", err)
	}
}
func (c *console) respond(w http.ResponseWriter, v any, err error) {
	if err == nil {
		writeJSON(w, 200, v)
		return
	}
	var upstream *UpstreamError
	var unready *accountNotReady
	switch {
	case errors.Is(err, errAccountExists):
		apiError(w, 409, "account_exists", "该账号 ID 已注册")
	case errors.As(err, &unready):
		apiError(w, 409, "account_not_ready", unready.Error())
	case errors.Is(err, ErrRevisionConflict):
		apiError(w, 409, "conflict", "配置已被其他会话修改，请重新加载后再保存")
	case errors.Is(err, ErrInvalidPolicy):
		apiError(w, 400, "invalid_settings", err.Error())
	case errors.Is(err, ErrAccountBusy):
		apiError(w, 409, "account_busy", "账号有在途任务或授权操作，暂时无法切换身份")
	case errors.As(err, &upstream):
		apiError(w, upstream.Status, "account_error", upstream.Message)
	default:
		log.Printf("console: %v", err)
		apiError(w, 500, "console_error", "管理操作未完成，请检查服务日志")
	}
}
func parseFilter(r *http.Request, key string) (adminrepo.Filters, error) {
	q := r.URL.Query()
	f := adminrepo.Filters{Page: 1, Limit: 20, State: q.Get(key), Account: q.Get("account"), Search: strings.TrimSpace(q.Get("q"))}
	var err error
	if q.Has("page") {
		f.Page, err = strconv.Atoi(q.Get("page"))
		if err != nil {
			return f, err
		}
	}
	if q.Has("limit") {
		f.Limit, err = strconv.Atoi(q.Get("limit"))
		if err != nil {
			return f, err
		}
	}
	if f.Limit < 1 || f.Limit > 100 || f.Page < 1 || f.Page > 1000000 || len(f.Search) > 160 || len(f.Account) > 64 {
		return f, errors.New("invalid filters")
	}
	if key == "status" && q.Has("kind") {
		f.Kind = q.Get("kind")
		if len(q["kind"]) != 1 || (f.Kind != "image" && f.Kind != "video") {
			return f, errors.New("invalid job type")
		}
	}
	if f.State != "" {
		allowed := []string{"queued", "in_progress", "completed", "failed"}
		if key == "level" {
			allowed = []string{"info", "warn", "error"}
		}
		if !slices.Contains(allowed, f.State) {
			return f, errors.New("invalid filter")
		}
	}
	return f, nil
}

type accountRow struct {
	subscriptionTrial
	MCPUnlimAvailable *bool  `json:"mcp_unlim_available,omitempty"`
	Plan              string `json:"plan,omitempty"`
	MCPTrial          bool   `json:"mcp_trial,omitempty"`
	TrialExpiresAt    int64  `json:"trial_expires_at,omitempty"`
	ID                string `json:"id"`
	Enabled           bool   `json:"enabled"`
	Active            int    `json:"active"`
	CooldownUntil     int64  `json:"cooldown_until,omitempty"`
	MaintenanceUntil  int64  `json:"maintenance_until,omitempty"`
	Status            string `json:"status"`
	Email             string `json:"email,omitempty"`
	Name              string `json:"name,omitempty"`
	Deletable         bool   `json:"deletable"`
	Onboarding        bool   `json:"onboarding,omitempty"`
}

func (c *console) accountRows(ctx context.Context) ([]accountRow, int, error) {
	states, err := c.repo.AccountStates(ctx)
	if err != nil {
		return nil, 0, err
	}
	ids := c.g.accountIDs()
	pending, err := c.onboardingIDs(ctx, false)
	if err != nil {
		return nil, 0, err
	}
	temporary := make(map[string]bool, len(pending))
	for _, id := range pending {
		temporary[id] = true
	}
	notes, err := c.g.store.trialNotes(ctx, "")
	if err != nil {
		return nil, 0, err
	}
	rows := make([]accountRow, 0, len(ids))
	for _, id := range ids {
		state := states[id]
		info := c.g.cachedReadiness(id)
		managed := c.g.isManaged(id)
		if !managed && !info.Configured && info.Status != "ready" && info.Status != "workspace_required" && state.Active == 0 && state.MaintenanceUntil <= time.Now().Unix() {
			continue
		}
		rows = append(rows, accountRow{ID: id, Enabled: info.Status == "ready", Active: state.Active, CooldownUntil: state.CooldownUntil, MaintenanceUntil: state.MaintenanceUntil, Status: info.Status, Email: info.Email, Name: info.Name, Plan: info.Plan, subscriptionTrial: notes.display(id, info), MCPTrial: info.MCPTrial, MCPUnlimAvailable: info.MCPUnlimAvailable, TrialExpiresAt: info.TrialExpiresAt, Deletable: managed, Onboarding: temporary[id]})
	}
	active := 0
	for _, state := range states {
		active += state.Active
	}
	return rows, active, nil
}
func (c *console) overview(w http.ResponseWriter, r *http.Request) {
	period := r.URL.Query().Get("range")
	if period == "" {
		period = "24h"
	}
	if period != "24h" && period != "7d" {
		apiError(w, 400, "invalid_period", "请选择 24h 或 7d")
		return
	}
	ctx := r.Context()
	p, err := c.settings(ctx)
	if err != nil {
		c.respond(w, nil, err)
		return
	}
	accounts, active, err := c.accountRows(ctx)
	if err != nil {
		c.respond(w, nil, err)
		return
	}
	activity, err := c.repo.Activity(ctx, period, time.Now())
	if err != nil {
		c.respond(w, nil, err)
		return
	}
	counts := map[string]int{"total": 0, "completed": 0, "failed": 0, "active": active}
	for _, v := range activity.Series {
		counts["total"] += v.Total
		counts["completed"] += v.Completed
		counts["failed"] += v.Failed
	}
	recent, err := c.repo.Jobs(ctx, adminrepo.Filters{Page: 1, Limit: 5})
	if err != nil {
		c.respond(w, nil, err)
		return
	}
	loads := loadPage(accounts, active, p, "", 1, 5)
	media, err := c.repo.MediaTotals(ctx)
	if err != nil {
		c.respond(w, nil, err)
		return
	}
	writeJSON(w, 200, map[string]any{
		"metrics": counts, "accounts": loads.Items, "settings": p, "series": activity.Series,
		"by_kind": activity.ByKind, "recent": recent.Items, "media_storage": media,
	})
}
func (c *console) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /admin/api/overview", c.overview)
	mux.HandleFunc("GET /admin/api/account-loads", c.accountLoads)
	c.onboardingRoutes(mux)
	c.mediaSettingsRoutes(mux)
	c.mediaShareRoutes(mux)
	mux.HandleFunc("DELETE /admin/api/jobs/{id}", c.deleteJob)
	c.registerEventDeletion(mux)
	mux.HandleFunc("GET /admin/api/jobs", func(w http.ResponseWriter, r *http.Request) {
		f, err := parseFilter(r, "status")
		if err != nil {
			apiError(w, 400, "invalid_filter", "任务筛选或分页参数无效")
			return
		}
		v, err := c.repo.Jobs(r.Context(), f)
		c.respond(w, v, err)
	})
	mux.HandleFunc("GET /admin/api/logs", func(w http.ResponseWriter, r *http.Request) {
		f, err := parseFilter(r, "level")
		if err != nil {
			apiError(w, 400, "invalid_filter", "日志筛选或分页参数无效")
			return
		}
		v, err := c.repo.Events(r.Context(), f)
		c.respond(w, v, err)
	})
	mux.HandleFunc("GET /admin/api/settings", func(w http.ResponseWriter, r *http.Request) { v, err := c.settings(r.Context()); c.respond(w, v, err) })
	mux.HandleFunc("PUT /admin/api/settings", func(w http.ResponseWriter, r *http.Request) {
		var p configView
		if err := decodeJSON(http.MaxBytesReader(w, r.Body, 32<<10), &p); err != nil {
			apiError(w, 400, "invalid_request", "调度配置格式无效")
			return
		}
		v, err := c.saveSettings(r.Context(), SchedulingPolicy{Revision: p.Revision, PerAccount: p.PerAccount, Global: p.Global, PollSeconds: p.PollSeconds, PollParallelism: p.PollParallelism, PollPerAccount: p.PollPerAccount, PausedAccounts: p.Disabled})
		if err != nil {
			c.respond(w, nil, err)
			return
		}
		c.audit(r.Context(), "info", "settings.updated", fmt.Sprintf("保存调度配置 v%d，同时生成上限 %d，轮询并发 %d", v.Revision, v.Global, v.PollParallelism), "", "")
		c.respond(w, configView{Revision: v.Revision, PerAccount: v.PerAccount, Global: v.Global, PollSeconds: v.PollSeconds, PollParallelism: v.PollParallelism, PollPerAccount: v.PollPerAccount}, nil)
	})
	mux.HandleFunc("POST /admin/api/accounts", func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			ID string `json:"id"`
		}
		if err := decodeJSON(http.MaxBytesReader(w, r.Body, 1024), &input); err != nil {
			apiError(w, 400, "invalid_request", "请提供有效的账号 ID")
			return
		}
		if err := c.g.register(r.Context(), input.ID); err != nil {
			c.respond(w, nil, err)
			return
		}
		c.audit(r.Context(), "info", "account.created", "已登记账号，等待授权", input.ID, "")
		writeJSON(w, http.StatusCreated, accountRow{ID: input.ID, Status: "login_required", Deletable: true})
	})
	mux.HandleFunc("GET /admin/api/accounts", func(w http.ResponseWriter, r *http.Request) {
		rows, _, err := c.accountRows(r.Context())
		c.respond(w, map[string]any{"items": rows}, err)
	})
	registered := func(fn func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			id := r.PathValue("id")
			if _, ok := c.g.worker(id); !ok {
				apiError(w, 404, "unknown_worker", "未找到此账号")
				return
			}
			fn(w, r, id)
		}
	}
	mux.HandleFunc("GET /admin/api/settings/proxy", c.getUpstreamProxy)
	mux.HandleFunc("PUT /admin/api/settings/proxy", c.updateUpstreamProxy)
	mux.HandleFunc("GET /admin/api/accounts/{id}/proxy", registered(func(w http.ResponseWriter, r *http.Request, _ string) {
		c.getUpstreamProxy(w, r)
	}))
	mux.HandleFunc("PUT /admin/api/accounts/{id}/proxy", registered(func(w http.ResponseWriter, r *http.Request, _ string) {
		c.updateUpstreamProxy(w, r)
	}))
	mux.HandleFunc("GET /admin/api/accounts/{id}", registered(func(w http.ResponseWriter, r *http.Request, id string) {
		v, err := c.accounts.Inspect(r.Context(), id)
		if err == nil {
			var notes trialNotes
			notes, err = c.g.store.trialNotes(r.Context(), id)
			v.subscriptionTrial = notes.display(id, v)
		}
		c.respond(w, v, err)
	}))
	mux.HandleFunc("PUT /admin/api/accounts/{id}/subscription-trial", registered(c.setSubscriptionTrial))
	mux.HandleFunc("POST /admin/api/accounts/{id}/login", registered(func(w http.ResponseWriter, r *http.Request, id string) {
		v, err := c.accounts.StartLogin(r.Context(), id)
		if err == nil && v.Active() {
			c.audit(r.Context(), "info", "account.login_started", "已启动官方账号授权流程", id, "")
		}
		c.respond(w, v, err)
	}))
	mux.HandleFunc("GET /admin/api/accounts/{id}/login", registered(func(w http.ResponseWriter, r *http.Request, id string) {
		v, err := c.accounts.LoginStatus(r.Context(), id)
		c.respond(w, v, err)
	}))
	mux.HandleFunc("POST /admin/api/accounts/{id}/login/callback", registered(c.completeLogin))
	mux.HandleFunc("DELETE /admin/api/accounts/{id}/login", registered(func(w http.ResponseWriter, r *http.Request, id string) {
		err := c.accounts.CancelLogin(r.Context(), id)
		c.respond(w, map[string]bool{"ok": err == nil}, err)
	}))
	mux.HandleFunc("PUT /admin/api/accounts/{id}/workspace", registered(func(w http.ResponseWriter, r *http.Request, id string) {
		var p struct {
			WorkspaceID string `json:"workspace_id"`
		}
		if err := decodeJSON(http.MaxBytesReader(w, r.Body, 4096), &p); err != nil || !identifier.MatchString(p.WorkspaceID) {
			apiError(w, 400, "invalid_workspace", "请选择有效的工作区")
			return
		}
		err := c.accounts.SetWorkspace(r.Context(), id, p.WorkspaceID)
		if err == nil {
			_, err = c.g.refreshReadiness(r.Context(), id)
			c.audit(r.Context(), "info", "account.workspace_changed", "已切换计费工作区", id, "")
		}
		c.respond(w, map[string]bool{"ok": err == nil}, err)
	}))
	return mux
}

func buildConsole(g *gateway, key, dir string) (http.Handler, *accountManager, error) {
	if len(key) < 32 || strings.ContainsAny(key, " \t\n\r") {
		return nil, nil, errors.New("set H2_ADMIN_KEY to a private admin key with at least 32 characters")
	}
	if _, reuse := g.projects[sha256.Sum256([]byte(key))]; reuse {
		return nil, nil, errors.New("use a dedicated H2_ADMIN_KEY")
	}
	if g.registry != nil && g.registry.token == key {
		return nil, nil, errors.New("use a dedicated H2_ADMIN_KEY")
	}
	for _, worker := range g.workers {
		if worker.token == key {
			return nil, nil, errors.New("use a dedicated H2_ADMIN_KEY")
		}
	}
	repo, err := adminrepo.Open(context.Background(), g.store.db)
	if err != nil {
		return nil, nil, err
	}
	g.events = repo
	if _, err = g.store.db.Exec("CREATE TABLE IF NOT EXISTS onboarding_accounts(id TEXT PRIMARY KEY, expires_at INTEGER NOT NULL)"); err != nil {
		return nil, nil, err
	}
	c := &console{g: g, repo: repo, accounts: newAccountManager(g.worker, g.store)}
	c.accounts.changing = g.invalidateReadiness
	c.accounts.completed = func(id, status string) {
		level, msg := "warn", "账号授权已结束，请重新发起授权"
		switch status {
		case "succeeded":
			level, msg = "info", "账号授权已完成"
		case "canceled":
			level, msg = "info", "已取消账号授权"
		case "expired":
			msg = "账号授权已过期"
		}
		c.audit(context.Background(), level, "account.login_"+status, msg, id, "")
		ctx, cancel := context.WithTimeout(c.accounts.ctx, 30*time.Second)
		defer cancel()
		c.settleOnboarding(ctx, id, status == "succeeded")
		if _, ok := g.worker(id); ok {
			_, _ = g.refreshReadiness(ctx, id)
		}
	}
	sessions := adminsession.New(key, func(r *http.Request, event string) {
		level, message := "info", "管理员已登录"
		if event == "admin.login_failed" {
			level, message = "warn", "管理密钥验证失败"
		}
		if event == "admin.logout" {
			message = "管理员已退出"
		}
		c.audit(r.Context(), level, event, message, "", "")
	})
	mux := http.NewServeMux()
	mux.HandleFunc("/admin/api/session", sessions.Handler)
	mux.Handle("/admin/api/", sessions.Protect(c.routes()))
	mux.Handle("/admin/", staticConsole(dir))
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin/", http.StatusTemporaryRedirect)
	})
	mux.Handle("/", g.handler())
	c.audit(context.Background(), "info", "gateway.started", "网关管理服务已启动", "", "")
	c.accounts.watchers.Add(1)
	go func() { defer c.accounts.watchers.Done(); c.recoverOnboarding() }()
	return mux, c.accounts, nil
}

func staticConsole(dir string) http.Handler {
	files := http.FileServerFS(os.DirFS(dir))
	serve := http.StripPrefix("/admin/", files)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self'; connect-src 'self'; object-src 'none'; frame-ancestors 'none'; form-action 'self'; base-uri 'self'")
		switch {
		case r.URL.Path == "/admin/":
			w.Header().Set("Cache-Control", "no-cache")
		case strings.HasPrefix(r.URL.Path, "/admin/assets/") && !strings.HasSuffix(r.URL.Path, "/"):
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		case strings.HasSuffix(r.URL.Path, "/"):
			http.NotFound(w, r)
			return
		}
		serve.ServeHTTP(w, r)
	})
}
