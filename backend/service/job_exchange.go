package service

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const maxExchangeBytes = 64 << 10

type exchangeContextKey struct{}

type submissionExchange struct {
	request string
	jobID   string // Set only by the transaction that first reserved this job.
}

func exchangeFromContext(ctx context.Context) *submissionExchange {
	e, _ := ctx.Value(exchangeContextKey{}).(*submissionExchange)
	return e
}

var (
	exchangeURL         = regexp.MustCompile("(?i)https?://[^\\s<>\"']+")
	exchangeBearer      = regexp.MustCompile("(?i)\\bBearer[ \\t]+[a-z0-9._~+/=-]+")
	exchangeInlineMedia = regexp.MustCompile("(?i)data:[^\\s,]*;base64,[a-z0-9+/=_-]+")
	exchangePrivateKey  = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|$)`)
	exchangeBase64      = regexp.MustCompile(`^[A-Za-z0-9+/_=-]{128,}$`)
	exchangeKeyParts    = strings.NewReplacer("_", "", "-", "", ".", "", " ", "")
)

func exchangeText(s string) string {
	if strings.EqualFold(s[:min(len(s), 5)], "data:") && strings.Contains(strings.ToLower(s[:min(len(s), 256)]), ";base64,") {
		return "[已省略媒体数据]"
	}
	if strings.Contains(s, "PRIVATE KEY-----") {
		s = exchangePrivateKey.ReplaceAllString(s, "[已隐藏私钥]")
	}
	s = exchangeInlineMedia.ReplaceAllString(s, "[已省略媒体数据]")
	s = exchangeURL.ReplaceAllStringFunc(s, func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil {
			return "[已省略链接]"
		}
		u.User, u.RawQuery, u.Fragment, u.ForceQuery = nil, "", "", false
		return u.String()
	})
	s = exchangeBearer.ReplaceAllString(s, "Bearer [已隐藏]")
	return s
}

func clipExchangeText(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit] + "…[已截断]"
}

func exchangeValue(key string, value any) any {
	name := strings.ToLower(exchangeKeyParts.Replace(key))
	switch {
	case strings.Contains(name, "password"), strings.Contains(name, "secret"),
		strings.Contains(name, "credential"), strings.HasSuffix(name, "token"),
		strings.HasSuffix(name, "apikey"), strings.HasSuffix(name, "accesskeyid"),
		strings.HasSuffix(name, "authorization"), strings.HasSuffix(name, "privatekey"),
		name == "cookie", name == "setcookie", name == "signature":
		return "[已隐藏]"
	}
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, child := range v {
			out[k] = exchangeValue(k, child)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, child := range v {
			out[i] = exchangeValue(key, child)
		}
		return out
	case string:
		if name == "data" || name == "b64json" || name == "base64" || (name == "reference" && exchangeBase64.MatchString(v)) {
			return fmt.Sprintf("[已省略编码数据，%d 个字符]", len(v))
		}
		return clipExchangeText(exchangeText(v), 16<<10)
	default:
		return value
	}
}

// Keep ordinary envelopes as structured JSON. Large envelopes retain a
// readable, redacted preview and an explicit truncation marker.
func encodeExchange(envelope map[string]any) string {
	body, err := json.Marshal(envelope["body"])
	if err != nil {
		return `{"omitted":true}`
	}
	if len(body) <= maxExchangeBytes {
		envelope["body"] = json.RawMessage(body)
		raw, err := json.Marshal(envelope)
		if err == nil && len(raw) <= maxExchangeBytes {
			return string(raw)
		}
	}
	envelope["body"] = map[string]any{"truncated": true, "preview": clipExchangeText(string(body), 8<<10)}
	raw, _ := json.Marshal(envelope)
	return string(raw)
}

func recordRequest(r *http.Request, fields map[string]any, uploads []VideoMedia) {
	exchange := exchangeFromContext(r.Context())
	if exchange == nil {
		return
	}
	ct, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
	request := map[string]any{"method": r.Method, "path": r.URL.Path, "content_type": strings.TrimSpace(ct), "body": exchangeValue("", fields)}
	if len(uploads) > 0 {
		files := make([]map[string]any, 0, len(uploads))
		for _, f := range uploads {
			files = append(files, map[string]any{"field": f.Role, "size_bytes": len(f.Data), "content_type": http.DetectContentType(f.Data)})
		}
		request["files"] = files
	}
	if strict, _ := unlimitedOnly(r.Header); strict {
		request["billing_mode"] = "unlimited"
	}
	exchange.request = encodeExchange(request)
}

type submissionWriter struct {
	http.ResponseWriter
	response map[string]any
	writeErr bool
}

// Allow http.ResponseController to reach the underlying image write deadline.
func (w *submissionWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *submissionWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if err != nil || n != len(p) {
		w.writeErr = true
	}
	return n, err
}

func jsonResponseSnapshot(status int, body any) map[string]any {
	// Normalize typed maps and response structs just as the public JSON encoder
	// does. Keep integers intact, including native model parameters.
	var value any
	raw, err := json.Marshal(body)
	if err == nil {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		err = d.Decode(&value)
	}
	if err != nil {
		value = "[无法记录响应体]"
	}
	return map[string]any{"status": status, "body": exchangeValue("", value)}
}

func (w *submissionWriter) imageResponse(created int64, mime string, size int, native bool) {
	item := map[string]any{"b64_json": "[已省略图片数据]"}
	if native {
		item["mime_type"] = mime
	}
	w.response = map[string]any{
		"status": http.StatusOK, "body": map[string]any{"created": created, "data": []any{item}},
		"media": map[string]any{"content_type": mime, "size_bytes": size},
	}
}

func (g *gateway) recordSubmission(next func(http.ResponseWriter, *http.Request, project)) func(http.ResponseWriter, *http.Request, project) {
	return func(w http.ResponseWriter, r *http.Request, p project) {
		exchange := &submissionExchange{}
		out := &submissionWriter{ResponseWriter: w}
		next(out, r.WithContext(context.WithValue(r.Context(), exchangeContextKey{}, exchange)), p)
		if exchange.jobID == "" || out.response == nil {
			return
		}
		if out.writeErr {
			out.response["delivery_interrupted"] = true
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
		defer cancel()
		_, err := g.store.db.ExecContext(ctx, "UPDATE job_exchanges SET response_json=? WHERE job_id=?", encodeExchange(out.response), exchange.jobID)
		if err != nil {
			log.Printf("record submission response for %s: %v", exchange.jobID, err)
		}
	}
}

// A video POST normally returns queued. Retain the first terminal GET response
// separately so subsequent polls or idempotent POSTs never replace the receipt.
func (s *Store) recordStatusResponse(ctx context.Context, id string, body any) {
	var pending bool
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM job_exchanges WHERE job_id=? AND status_json IS NULL)", id).Scan(&pending)
	if err == nil && pending {
		_, err = s.db.ExecContext(ctx, "UPDATE job_exchanges SET status_json=? WHERE job_id=? AND status_json IS NULL", encodeExchange(jsonResponseSnapshot(200, body)), id)
	}
	if err != nil && ctx.Err() == nil {
		log.Printf("record terminal status response for %s: %v", id, err)
	}
}

type jobExchangeDetail struct {
	Request        json.RawMessage `json:"request"`
	Response       json.RawMessage `json:"response"`
	StatusResponse json.RawMessage `json:"status_response"`
}

func (c *console) jobExchange(w http.ResponseWriter, r *http.Request) {
	var request, response, status []byte
	err := c.g.store.db.QueryRowContext(r.Context(), `SELECT e.request_json,e.response_json,e.status_json
		FROM jobs j LEFT JOIN job_exchanges e ON e.job_id=j.id WHERE j.id=?`, r.PathValue("id")).Scan(&request, &response, &status)
	if errors.Is(err, sql.ErrNoRows) {
		apiError(w, 404, "job_not_found", "任务不存在。")
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	c.respond(w, jobExchangeDetail{request, response, status}, err)
}
