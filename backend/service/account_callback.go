package service

import (
	"context"
	"crypto/sha256"
	"net/http"
	"net/url"
	"strings"
	"time"

	"higgsfield2api/backend/internal/workerlogin"
)

func callbackReply(rawQuery string) (workerlogin.Reply, error) {
	q, err := url.ParseQuery(rawQuery)
	reply := workerlogin.Reply{State: q.Get("state"), Code: q.Get("code"), Error: q.Get("error")}
	if err != nil || len(rawQuery) > 8192 || len(q["state"]) != 1 || len(q["code"]) > 1 || len(q["error"]) > 1 ||
		(q.Has("code") == q.Has("error")) || (q.Has("iss") && (len(q["iss"]) != 1 || q.Get("iss") != mcpIssuer)) || !reply.Valid() {
		return workerlogin.Reply{}, &UpstreamError{Status: 400, Message: "授权回调参数无效，请粘贴授权完成后地址栏中的完整地址"}
	}
	return reply, nil
}

// CompleteLogin accepts a browser's final loopback URL as data. It never fetches
// the URL, changes the OAuth redirect URI, or stores the authorization code.
func (m *accountManager) CompleteLogin(ctx context.Context, id, raw string) error {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 9216 || u.Scheme != "http" || u.User != nil || u.Opaque != "" ||
		strings.Contains(raw, "#") || !workerlogin.ValidCallbackHost(u.Host) || u.EscapedPath() != "/callback" {
		return &UpstreamError{Status: 400, Message: "请粘贴以 http://127.0.0.1:8766/callback 或 http://localhost:8766/callback 开头的完整授权回调地址"}
	}
	reply, err := callbackReply(u.RawQuery)
	if err != nil {
		return err
	}
	return m.completeCallback(ctx, id, reply)
}

// A route is consumed once, whether submitted manually or received by the
// loopback listener. A callback pasted into another account must not consume it.
func (m *accountManager) completeCallback(ctx context.Context, id string, reply workerlogin.Reply) error {
	key := sha256.Sum256([]byte(reply.State))
	m.mu.Lock()
	route, ok := m.routes[key]
	if ok && route.expires <= time.Now().Unix() {
		delete(m.routes, key)
		ok = false
	}
	if ok && id != "" && route.account != id {
		ok = false
	}
	if ok {
		delete(m.routes, key)
	}
	m.mu.Unlock()
	if !ok {
		return &UpstreamError{Status: 400, Message: "此授权已失效、已提交或不属于当前账号，请核对授权页面或重新获取链接"}
	}
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	account, err := m.worker(route.account)
	if err == nil {
		err = account.call(callCtx, "POST", "/internal/account/login/callback", reply, &struct{}{})
	}
	if err != nil {
		return &UpstreamError{Status: 400, Message: "Higgsfield 授权未完成，请在管理台查看账号状态并重新获取授权链接"}
	}
	return nil
}

func (c *console) completeLogin(w http.ResponseWriter, r *http.Request, id string) {
	var input struct {
		URL string `json:"url"`
	}
	if decodeJSON(http.MaxBytesReader(w, r.Body, 16<<10), &input) != nil {
		apiError(w, 400, "invalid_callback", "请输入完整授权回调地址")
		return
	}
	err := c.accounts.CompleteLogin(r.Context(), id, input.URL)
	c.respond(w, map[string]bool{"ok": err == nil}, err)
}
