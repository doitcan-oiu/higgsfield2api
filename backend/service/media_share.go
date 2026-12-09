package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"higgsfield2api/backend/internal/errtext"
)

type mediaShare struct {
	URL       string `json:"url"`
	ExpiresAt int64  `json:"expires_at,omitempty"`
	URLType   string `json:"url_type,omitempty"`
}

// Use the public domain of the bucket that actually holds this object. The
// gateway origin and authenticated S3 endpoint serve different protocols.
func objectPublicURL(p mediaStorageProfile, key string) string {
	if p.Backend != "s3" || p.PublicObjectURL == "" {
		return ""
	}
	typ, err := mediaKeyType(key)
	if err != nil || (typ == "image/svg+xml" && !strings.HasSuffix(key, ".download.svg")) {
		// Older SVG objects lack attachment metadata. Keep their signed gateway
		// download, which supplies the missing Content-Disposition header.
		return ""
	}
	return p.PublicObjectURL + "/" + key
}

func shareOrigin(r *http.Request, configured string) string {
	if configured != "" {
		return strings.TrimRight(configured, "/")
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	return (&url.URL{Scheme: scheme, Host: r.Host}).String()
}

func mediaSignature(key [32]byte, owner, id string, exp int64) []byte {
	h := hmac.New(sha256.New, key[:])
	fmt.Fprintf(h, "h2api-archived-media-v1\n%s\n%s\n%d", owner, id, exp)
	return h.Sum(nil)
}

func (g *gateway) mediaLink(r *http.Request, j Job, a mediaArchive) (mediaShare, error) {
	if a.Status == "ready" && a.Backend == "s3" {
		p, err := g.store.mediaStorageProfile(r.Context(), a.profileID)
		if err != nil {
			return mediaShare{}, err
		}
		if direct := objectPublicURL(p, a.key); direct != "" {
			return mediaShare{URL: direct, URLType: "public_object"}, nil
		}
	}
	settings, err := g.store.mediaSettings(r.Context())
	if err != nil {
		return mediaShare{}, err
	}
	for key, p := range g.projects {
		if p.ID != j.OwnerID {
			continue
		}
		exp := time.Now().Add(time.Hour).Unix()
		q := url.Values{"project": {p.ID}, "expires": {strconv.FormatInt(exp, 10)}, "sig": {hex.EncodeToString(mediaSignature(key, p.ID, j.ID, exp))}}
		path := (&url.URL{Path: "/v1/media/" + j.ID + "/content", RawQuery: q.Encode()}).String()
		return mediaShare{URL: shareOrigin(r, settings.PublicBaseURL) + path, ExpiresAt: exp}, nil
	}
	return mediaShare{}, errors.New("project key unavailable")
}

func archiveResponseError(w http.ResponseWriter, err error) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("x-should-retry", "false")
	switch {
	case errors.Is(err, errMediaPending), errors.Is(err, context.DeadlineExceeded):
		w.Header().Set("Retry-After", "3")
		apiError(w, 503, "media_pending", "媒体正在转存，请稍后重试。")
	case errors.Is(err, errMediaRetrying):
		w.Header().Set("Retry-After", "10")
		apiError(w, 503, "media_storage_retry", "媒体转存未完成，系统会自动重试。可在任务详情查看原因。")
	default:
		apiError(w, 502, "media_storage_unavailable", "无法读取媒体存储，请检查存储设置与服务状态。")
	}
}

func (g *gateway) storeResponse(ctx context.Context, a mediaArchive, method, byteRange string) (*http.Response, error) {
	profile, err := g.store.mediaStorageProfile(ctx, a.profileID)
	if err != nil {
		return nil, err
	}
	return openMedia(ctx, profile, g.store.mediaRoot, a.key, method, byteRange)
}

func (g *gateway) serveStored(w http.ResponseWriter, r *http.Request, a mediaArchive) {
	resp, err := g.storeResponse(r.Context(), a, r.Method, r.Header.Get("Range"))
	if err != nil {
		archiveResponseError(w, err)
		return
	}
	defer resp.Body.Close()
	serveMediaResponse(w, r, resp, a.mime)
}

// Copy only media response headers. Never relay upstream locations, cookies,
// bucket identifiers, access grants or a provider error body.
func serveMediaResponse(w http.ResponseWriter, r *http.Request, resp *http.Response, mime string) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if resp.StatusCode == 416 {
		w.Header().Set("Content-Range", resp.Header.Get("Content-Range"))
		w.WriteHeader(416)
		return
	}
	if resp.StatusCode != 200 && resp.StatusCode != 206 {
		apiError(w, 502, "download_failed", "The media file is unavailable.")
		return
	}
	for _, h := range []string{"Content-Length", "Content-Range", "Accept-Ranges", "ETag", "Last-Modified"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.Header().Set("Content-Type", mime)
	setImageDownloadSafety(w, mime, r.PathValue("id"))
	setVideoDownloadSafety(w, mime, r.PathValue("id"))
	w.WriteHeader(resp.StatusCode)
	if r.Method != http.MethodHead {
		if _, err := io.Copy(w, resp.Body); err != nil {
			panic(http.ErrAbortHandler)
		}
	}
}

func (g *gateway) sharedMediaContent(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	id, owner := r.PathValue("id"), q.Get("project")
	expires, err := strconv.ParseInt(q.Get("expires"), 10, 64)
	sig, sigErr := hex.DecodeString(q.Get("sig"))
	allowed := false
	if err == nil && expires > time.Now().Unix() && sigErr == nil && len(sig) == sha256.Size {
		for key, p := range g.projects {
			if p.ID == owner && hmac.Equal(sig, mediaSignature(key, owner, id, expires)) {
				allowed = true
				break
			}
		}
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if !allowed {
		apiError(w, 403, "invalid_media_url", "分享链接无效或已到期。")
		return
	}
	j, err := g.store.Get(r.Context(), owner, id)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && j.Status != "completed") {
		apiError(w, 404, "media_not_found", "媒体不存在。")
		return
	}
	if err != nil {
		archiveResponseError(w, err)
		return
	}
	a, err := g.store.readArchive(r.Context(), j.ID)
	if err != nil || a.Status != "ready" {
		apiError(w, 404, "media_not_found", "媒体尚未转存。")
		return
	}
	g.serveStored(w, r, a)
}

func (g *gateway) writeVideo(w http.ResponseWriter, r *http.Request, j Job) {
	result := video(j)
	if j.Status == "completed" {
		a, err := g.store.mediaForJob(r.Context(), j, true)
		if err != nil {
			archiveResponseError(w, err)
			return
		}
		if a.Status != "off" {
			result["media_status"] = a.Status
			w.Header().Set("Cache-Control", "private, no-store")
		}
		// SDK polling stops on "completed". Keep it polling until the gateway
		// can actually deliver the file, including during a storage retry.
		if a.Status == "pending" || a.Status == "retrying" {
			result["status"] = "in_progress"
			result["progress"] = 99
			delete(result, "completed_at")
		} else if j.PromptTokens != nil {
			result["usage"] = map[string]int64{"prompt_tokens": *j.PromptTokens}
			result["usage_source"] = "local_tokenizer"
		}
		if j.IsDraft && result["status"] == "completed" {
			result["draft_id"] = j.ID
		}
		if a.Status == "ready" {
			link, err := g.mediaLink(r, j, a)
			if err != nil {
				archiveResponseError(w, err)
				return
			}
			result["url"] = link.URL
			if link.URLType != "" {
				result["url_type"] = link.URLType
			} else {
				result["expires_at"] = link.ExpiresAt
			}
		}
		mime := j.MIMEType
		if a.Status == "ready" && a.mime != "" {
			mime = a.mime
		}
		if mime != "" {
			result["mime_type"] = mime
		}
	}
	if r.Method == http.MethodGet && (result["status"] == "completed" || result["status"] == "failed") {
		g.store.recordStatusResponse(r.Context(), j.ID, result)
	}
	writeJSON(w, 200, result)
}

func (c *console) mediaShareRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /admin/api/jobs/{id}/exchange", c.jobExchange)
	getJob := func(w http.ResponseWriter, r *http.Request) (Job, bool) {
		j, err := scanJob(c.g.store.db.QueryRowContext(r.Context(), "SELECT "+jobColumns+" FROM jobs WHERE id=?", r.PathValue("id")))
		if errors.Is(err, sql.ErrNoRows) {
			apiError(w, 404, "job_not_found", "任务不存在。")
			return j, false
		}
		if err != nil {
			c.respond(w, nil, err)
			return j, false
		}
		return j, true
	}
	thumbs := &thumbnailCache{entries: make(map[string]*cachedThumbnail)}
	mux.HandleFunc("GET /admin/api/jobs/{id}/preview", func(w http.ResponseWriter, r *http.Request) {
		if j, ok := getJob(w, r); ok {
			c.g.previewJob(w, r, j, thumbs)
		}
	})
	mux.HandleFunc("GET /admin/api/jobs/{id}/media", func(w http.ResponseWriter, r *http.Request) {
		j, ok := getJob(w, r)
		if !ok {
			return
		}
		a, err := c.g.store.mediaForJob(r.Context(), j, false)
		a.Message = errtext.Public(a.Message)
		c.respond(w, a, err)
	})
	mux.HandleFunc("POST /admin/api/jobs/{id}/share", func(w http.ResponseWriter, r *http.Request) {
		j, ok := getJob(w, r)
		if !ok {
			return
		}
		if j.Status != "completed" {
			apiError(w, 409, "media_not_complete", "任务完成后可以分享。")
			return
		}
		if err := c.g.store.retryMediaAtCurrentDestination(r.Context(), j); err != nil {
			archiveResponseError(w, err)
			return
		}
		a, err := c.g.store.awaitMedia(r.Context(), j, 5*time.Second)
		if err != nil {
			archiveResponseError(w, err)
			return
		}
		if a.Status == "off" {
			apiError(w, 409, "media_proxy_disabled", "请先在设置中开启该类型的媒体代理，再获取分享链接。")
			return
		}
		link, err := c.g.mediaLink(r, j, a)
		if err != nil {
			apiError(w, 409, "share_key_unavailable", "任务所属项目的签名密钥不可用。")
			return
		}
		w.Header().Set("Cache-Control", "private, no-store")
		writeJSON(w, 200, link)
	})
}
