package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"higgsfield2api/backend/internal/workerlogin"
)

type loginRoute struct {
	account string
	expires int64
}

type accountManager struct {
	lookup    func(string) (remote, bool)
	store     *Store
	mu        sync.Mutex
	routes    map[[32]byte]loginRoute
	running   map[string]chan struct{}
	ctx       context.Context
	cancel    context.CancelFunc
	watchers  sync.WaitGroup
	completed func(account, status string)
	changing  func(account string)
}

func newAccountManager(lookup func(string) (remote, bool), store *Store) *accountManager {
	ctx, cancel := context.WithCancel(context.Background())
	return &accountManager{lookup: lookup, store: store, routes: map[[32]byte]loginRoute{}, running: map[string]chan struct{}{}, ctx: ctx, cancel: cancel}
}

func (m *accountManager) Close() { m.cancel(); m.watchers.Wait() }

func (m *accountManager) worker(id string) (remote, error) {
	w, ok := m.lookup(id)
	if !ok {
		return remote{}, &UpstreamError{Status: 404, Message: "Unknown worker."}
	}
	return w, nil
}

func (m *accountManager) Inspect(ctx context.Context, id string) (accountInfo, error) {
	w, err := m.worker(id)
	var info accountInfo
	if err == nil {
		err = w.call(ctx, "GET", "/internal/account", nil, &info)
	}
	if err != nil {
		info = accountInfo{Status: "unavailable", Workspaces: []workspaceInfo{}}
	}
	return info, err
}

func (m *accountManager) begin(ctx context.Context, id string, ttl time.Duration) (string, error) {
	token, err := m.store.BeginAccountChange(ctx, id, ttl)
	if errors.Is(err, ErrAccountBusy) {
		return "", &UpstreamError{Status: 409, Message: "This account has active video jobs or is being configured."}
	}
	if err == nil && m.changing != nil {
		m.changing(id)
	}
	return token, err
}

func (m *accountManager) release(id, lease string) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	// A failed release expires in SQLite; an old owner cannot unlock a new lease.
	_ = m.store.EndAccountChange(ctx, id, lease)
}

func (m *accountManager) finish(id, lease, status string) {
	m.release(id, lease)
	if m.completed != nil && (status == "succeeded" || status == "failed" || status == "expired" || status == "canceled") {
		m.completed(id, status)
	}
}

func (m *accountManager) SetWorkspace(ctx context.Context, id, ws string) error {
	w, err := m.worker(id)
	if err != nil {
		return err
	}
	if !identifier.MatchString(ws) {
		return &UpstreamError{Status: 400, Message: "Invalid workspace ID."}
	}
	lease, err := m.begin(ctx, id, 3*time.Minute)
	if err != nil {
		return err
	}
	defer m.release(id, lease)
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 35*time.Second)
	defer cancel()
	return w.call(callCtx, "POST", "/internal/account/workspace", map[string]string{"id": ws}, &struct{}{})
}

func (m *accountManager) LoginStatus(ctx context.Context, id string) (loginInfo, error) {
	w, err := m.worker(id)
	if err != nil {
		return loginInfo{}, err
	}
	var info loginInfo
	err = w.call(ctx, "GET", "/internal/account/login", nil, &info)
	if err == nil && info.AuthorizeURL != "" {
		state, parseErr := workerlogin.AuthorizationState(info.AuthorizeURL)
		m.mu.Lock()
		route, ok := m.routes[sha256.Sum256([]byte(state))]
		m.mu.Unlock()
		if parseErr != nil || !ok || route.account != id || route.expires <= time.Now().Unix() {
			info.AuthorizeURL = ""
			info.Message = "The authorization link is no longer available. Start a new login after this session expires."
		}
	}
	return info, err
}

func (m *accountManager) StartLogin(ctx context.Context, id string) (loginInfo, error) {
	w, err := m.worker(id)
	if err != nil {
		return loginInfo{}, err
	}
	const ttl = workerlogin.Lifetime + 2*time.Minute
	lease, err := m.begin(ctx, id, ttl)
	if err != nil {
		return loginInfo{}, err
	}
	done := make(chan struct{})
	m.mu.Lock()
	m.running[id] = done
	m.mu.Unlock()
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 16*time.Second)
	defer cancel()
	var info loginInfo
	err = w.call(callCtx, "POST", "/internal/account/login", nil, &info)
	if err == nil && !info.Active() {
		m.finish(id, lease, info.Status)
		m.ended(id, done)
		return info, nil
	}
	var key [32]byte
	if err == nil {
		state, parseErr := workerlogin.AuthorizationState(info.AuthorizeURL)
		now := time.Now()
		if parseErr != nil || info.Status != "awaiting_authorization" || info.ExpiresAt <= now.Unix() || info.ExpiresAt > now.Add(ttl).Unix() {
			err = &UpstreamError{Status: 502, Message: "Worker returned an invalid authorization session."}
		} else {
			key = sha256.Sum256([]byte(state))
			m.mu.Lock()
			if _, exists := m.routes[key]; exists {
				err = &UpstreamError{Status: 409, Message: "A matching authorization is already pending."}
				key = [32]byte{}
			} else {
				m.routes[key] = loginRoute{id, info.ExpiresAt}
			}
			m.mu.Unlock()
		}
	}
	// Even if the response went missing, the worker might have started login.
	// Monitor its state independently of the browser before releasing the gate.
	m.watchers.Add(1)
	go m.watch(w, id, lease, key, ttl, done)
	if err != nil {
		return loginInfo{}, err
	}
	return info, nil
}

func (m *accountManager) ended(id string, done chan struct{}) {
	m.mu.Lock()
	if m.running[id] == done {
		delete(m.running, id)
	}
	close(done)
	m.mu.Unlock()
}

func (m *accountManager) CancelLogin(ctx context.Context, id string) error {
	w, err := m.worker(id)
	if err != nil {
		return err
	}
	m.mu.Lock()
	done := m.running[id]
	for key, route := range m.routes {
		if route.account == id {
			delete(m.routes, key)
		}
	}
	m.mu.Unlock()
	if err := w.call(ctx, "DELETE", "/internal/account/login", nil, &struct{}{}); err != nil {
		return err
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		case <-m.ctx.Done():
			return m.ctx.Err()
		}
	}
	return nil
}

func (m *accountManager) watch(w remote, id, lease string, key [32]byte, ttl time.Duration, done chan struct{}) {
	defer m.watchers.Done()
	defer m.ended(id, done)
	defer func() { m.mu.Lock(); delete(m.routes, key); m.mu.Unlock() }()
	timeout := time.NewTimer(ttl)
	defer timeout.Stop()
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return // worker can outlive this gateway; SQLite retains its lease
		case <-timeout.C:
			m.finish(id, lease, "expired")
			return
		case <-ticker.C:
			if _, available := m.lookup(id); !available {
				// Explicit deletion fences the account and stops its worker. Its
				// lease is already cleared; do not keep polling a retired account
				// or invoke completion cleanup while deletion holds lifecycle.
				return
			}
			ctx, cancel := context.WithTimeout(m.ctx, 3*time.Second)
			var info loginInfo
			err := w.call(ctx, "GET", "/internal/account/login", nil, &info)
			cancel()
			if err == nil && !info.Active() {
				if info.Status == "idle" {
					info.Status = "failed"
				}
				m.finish(id, lease, info.Status)
				return
			}
		}
	}
}

// Callback is mounted only on the separate loopback-published OAuth port.
// The unpredictable state generated by the worker binds a single
// browser callback to its original worker. No cookie or admin key is sent.
func (m *accountManager) Callback() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if r.Method != http.MethodGet || r.URL.Path != "/callback" || !workerlogin.ValidCallbackHost(r.Host) {
			http.NotFound(w, r)
			return
		}
		q, queryErr := url.ParseQuery(r.URL.RawQuery)
		reply := workerlogin.Reply{State: q.Get("state"), Code: q.Get("code"), Error: q.Get("error")}
		if queryErr != nil || len(r.URL.RawQuery) > 8192 || len(q["state"]) != 1 || len(q["code"]) > 1 || len(q["error"]) > 1 || (q.Has("iss") && (len(q["iss"]) != 1 || q.Get("iss") != mcpIssuer)) || !reply.Valid() {
			http.Error(w, "Invalid authorization response.", 400)
			return
		}
		key := sha256.Sum256([]byte(reply.State))
		m.mu.Lock()
		route, ok := m.routes[key]
		if ok {
			delete(m.routes, key)
		}
		m.mu.Unlock()
		if !ok || route.expires <= time.Now().Unix() {
			http.Error(w, "This authorization is no longer pending.", 400)
			return
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 20*time.Second)
		defer cancel()
		account, err := m.worker(route.account)
		if err == nil {
			err = account.call(ctx, "POST", "/internal/account/login/callback", reply, &struct{}{})
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if err != nil {
			http.Error(w, "Higgsfield authorization did not complete. Check the account in the dashboard.", 400)
			return
		}
		msg := "已收到授权。请关闭此窗口并返回管理台，网关会检查此账号的计费工作区。"
		if strings.TrimSpace(reply.Error) != "" {
			msg = "本次授权未完成。请关闭此窗口并返回管理台。"
		}
		fmt.Fprintln(w, msg)
	})
}
