package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
)

func signedUploadURL(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || !validMediaURL(u) || u.Fragment != "" {
		return nil, false
	}
	host := strings.ToLower(u.Hostname())
	if host == "higgsfield.ai" || strings.HasSuffix(host, ".higgsfield.ai") || host == "storage.googleapis.com" || strings.HasSuffix(host, ".storage.googleapis.com") || strings.HasSuffix(host, ".r2.cloudflarestorage.com") {
		return u, true
	}
	if strings.HasSuffix(host, ".amazonaws.com") {
		parts := strings.Split(strings.TrimSuffix(host, ".amazonaws.com"), ".")
		for _, p := range parts {
			if p == "s3" || strings.HasPrefix(p, "s3-") {
				return u, true
			}
		}
	}
	return nil, false
}

// A presigned object upload has its own grant. Forward the account's proxy but
// never its MCP bearer token, cookies, or the original client request headers.
func (m *mcpEngine) upload(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", toolFailure(400, "参考图无法打开。", false)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxImage+1))
	if err != nil {
		return "", toolFailure(400, "参考图无法读取。", false)
	}
	return m.uploadImage(ctx, data)
}

// The desktop client accepts upload fields inside any result envelope. Keep
// traversal deterministic while allowing both upload_url and url spellings.
func mcpUploadTarget(o toolObject) (id, rawURL string) {
	var walk func(json.RawMessage)
	walk = func(raw json.RawMessage) {
		if id != "" && rawURL != "" {
			return
		}
		var fields toolObject
		if json.Unmarshal(raw, &fields) == nil && fields != nil {
			if id == "" {
				id = fields.text("media_id")
			}
			if rawURL == "" {
				for _, key := range []string{"upload_url", "url"} {
					if value := fields.text(key); strings.HasPrefix(value, "http") {
						rawURL = value
						break
					}
				}
			}
			for _, key := range slices.Sorted(maps.Keys(fields)) {
				walk(fields[key])
			}
			return
		}
		var rows []json.RawMessage
		if json.Unmarshal(raw, &rows) == nil {
			for _, row := range rows {
				walk(row)
			}
		}
	}
	raw, _ := json.Marshal(o)
	walk(raw)
	return id, rawURL
}

func (m *mcpEngine) uploadImage(ctx context.Context, data []byte) (string, error) {
	suffix := imageSuffix(data)
	if len(data) > maxImage || suffix == "" {
		return "", toolFailure(400, "参考图的大小或类型无效。", false)
	}
	return m.uploadMedia(ctx, data)
}

func (m *mcpEngine) uploadMedia(ctx context.Context, data []byte) (string, error) {
	info, err := mediaMetadata(data)
	if err != nil {
		return "", toolFailure(400, err.Error(), false)
	}
	o, err := m.invoke(ctx, "media_upload", map[string]any{"files": []map[string]string{{"filename": "reference" + info.Suffix, "content_type": info.MIME}}}, false)
	if err != nil {
		return "", err
	}
	id, rawURL := mcpUploadTarget(o)
	u, ok := signedUploadURL(rawURL)
	if !ok || !upstreamJobID.MatchString(id) {
		return "", toolFailure(502, "Higgsfield MCP 返回了无效的上传目标。", false)
	}
	uploadCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(uploadCtx, http.MethodPut, u.String(), bytes.NewReader(data))
	if err != nil {
		return "", toolFailure(502, "无法创建参考图上传请求。", false)
	}
	req.Header.Set("Content-Type", info.MIME)
	req.Header.Set("User-Agent", "")
	client, err := m.uploadClient(uploadCtx)
	if err != nil {
		return "", err
	}
	// No redirects: a 307/308 would forward the user's reference image elsewhere.
	restricted := *client
	restricted.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	restricted.Jar = nil
	res, err := restricted.Do(req)
	if err != nil {
		return "", toolFailure(502, "Higgsfield MCP 参考图上传失败。", false)
	}
	_ = res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return "", toolFailure(502, "Higgsfield MCP 存储端拒绝了参考图。", false)
	}
	confirmation, err := m.invoke(ctx, "media_confirm", map[string]any{"type": info.Kind, "media_ids": []string{id}}, false)
	if err != nil {
		return "", err
	}
	if rows := confirmation.records("results"); len(rows) > 0 {
		row := rows[0]
		if len(rows) != 1 || (row.text("media_id") != "" && row.text("media_id") != id) || (row.text("status") != "" && row.text("status") != "uploaded") {
			return "", toolFailure(502, "Higgsfield MCP 未确认本次素材上传。", false)
		}
	}
	return id, nil
}
