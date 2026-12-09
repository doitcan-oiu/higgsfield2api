package service

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/image/draw"
)

const previewVideoLimit = int64(2 << 30)

var errInvalidPreview = errors.New("invalid preview asset")

type imagePreview struct {
	data []byte
	typ  string
}

type cachedThumbnail struct {
	ready chan struct{}
	image imagePreview
	err   error
	until time.Time
}

// Only reduced PNGs are cached. Simultaneous requests for the same job share
// a download and decode. The cache belongs to the authenticated console.
type thumbnailCache struct {
	mu      sync.Mutex
	entries map[string]*cachedThumbnail
}

func (c *thumbnailCache) get(ctx context.Context, id string, makeImage func() (imagePreview, error)) (imagePreview, error) {
	c.mu.Lock()
	now := time.Now()
	if e := c.entries[id]; e != nil && (e.until.IsZero() || now.Before(e.until)) {
		c.mu.Unlock()
		select {
		case <-e.ready:
			return e.image, e.err
		case <-ctx.Done():
			return imagePreview{}, ctx.Err()
		}
	}
	if len(c.entries) >= 128 {
		var oldestID string
		var oldest time.Time
		for k, e := range c.entries {
			if !e.until.IsZero() && (oldest.IsZero() || e.until.Before(oldest)) {
				oldestID, oldest = k, e.until
			}
		}
		if oldest.IsZero() {
			c.mu.Unlock()
			return imagePreview{}, errors.New("thumbnail queue full")
		}
		delete(c.entries, oldestID)
	}
	e := &cachedThumbnail{ready: make(chan struct{})}
	c.entries[id] = e
	c.mu.Unlock()
	preview, err := makeImage()
	c.mu.Lock()
	e.image, e.err, e.until = preview, err, time.Now().Add(5*time.Minute)
	if err != nil {
		delete(c.entries, id)
	}
	close(e.ready)
	c.mu.Unlock()
	return preview, err
}

func (g *gateway) previewJob(w http.ResponseWriter, r *http.Request, j Job, thumbs *thumbnailCache) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	query := r.URL.Query()
	for _, name := range []string{"thumbnail", "download"} {
		if vals, present := query[name]; present && (len(vals) != 1 || (vals[0] != "0" && vals[0] != "1")) {
			apiError(w, 400, "invalid_preview", "预览参数无效。")
			return
		}
	}
	small, download := query.Get("thumbnail") == "1", query.Get("download") == "1"
	if small && (j.Kind != "image" || download) {
		apiError(w, 400, "invalid_preview", "缩略图仅供图片预览。")
		return
	}
	if j.Status != "completed" {
		apiError(w, 409, "media_not_complete", "任务完成后可以预览或下载。")
		return
	}
	// Read without creating an archive, including for historical jobs where
	// the administrator has since enabled media storage.
	a, err := g.store.readArchive(r.Context(), j.ID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		archiveResponseError(w, err)
		return
	}
	open := func(ctx context.Context, method, byteRange string) (*http.Response, error) {
		if a.Status == "ready" {
			return g.storeResponse(ctx, a, method, byteRange)
		}
		return g.fetchCompletedAsset(ctx, j, method, byteRange)
	}
	switch j.Kind {
	case "image":
		ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
		defer cancel()
		// Bound full-resolution buffers until the response is written, even if a client stalls.
		select {
		case imageDeliverySlots <- struct{}{}:
			defer func() { <-imageDeliverySlots }()
		case <-ctx.Done():
			apiError(w, 503, "preview_busy", "图片预览繁忙，请稍后重试。")
			return
		}
		build := func() (imagePreview, error) { return readPreviewImage(ctx, open, small) }
		var preview imagePreview
		if small {
			preview, err = thumbs.get(ctx, j.ID, build)
		} else {
			preview, err = build()
		}
		if err != nil {
			apiError(w, 502, "preview_unavailable", "无法读取图片成品。")
			return
		}
		if small {
			w.Header().Set("Cache-Control", "private, max-age=60")
			w.Header().Add("Vary", "Cookie")
		}
		setPreviewDisposition(w, j.ID, preview.typ, download)
		w.Header().Set("Content-Type", preview.typ)
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(time.Minute))
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(preview.data))
	case "video":
		if err := previewVideo(w, r, j.ID, download, open); err != nil {
			apiError(w, 502, "preview_unavailable", "无法读取视频成品。")
		}
	default:
		apiError(w, 404, "preview_unavailable", "此任务没有可预览的成品。")
	}
}

type openPreview func(context.Context, string, string) (*http.Response, error)

func readPreviewImage(ctx context.Context, open openPreview, small bool) (imagePreview, error) {
	resp, err := open(ctx, http.MethodGet, "")
	if err != nil {
		return imagePreview{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength > maxImageDownload {
		return imagePreview{}, errInvalidPreview
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxImageDownload+1))
	if err != nil || len(data) > maxImageDownload || (resp.ContentLength > 0 && int64(len(data)) != resp.ContentLength) {
		return imagePreview{}, errInvalidPreview
	}
	cfg, format, err := imageConfig(bytes.NewReader(data))
	if err != nil {
		return imagePreview{}, err
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return imagePreview{}, err
	}
	if !small {
		return imagePreview{data, "image/" + format}, nil
	}
	long := max(160, cfg.Width, cfg.Height)
	dst := image.NewNRGBA(image.Rect(0, 0, max(1, cfg.Width*160/long), max(1, cfg.Height*160/long)))
	draw.ApproxBiLinear.Scale(dst, dst.Bounds(), img, img.Bounds(), draw.Src, nil)
	var buf bytes.Buffer
	if err := png.Encode(&buf, dst); err != nil {
		return imagePreview{}, err
	}
	return imagePreview{buf.Bytes(), "image/png"}, nil
}

func setPreviewDisposition(w http.ResponseWriter, id, typ string, download bool) {
	if !download {
		return
	}
	if !identifier.MatchString(id) {
		id = "result"
	}
	ext := strings.TrimPrefix(strings.TrimPrefix(typ, "image/"), "video/")
	if ext == "jpeg" {
		ext = "jpg"
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": id + "." + ext}))
}

func sniffPreviewVideo(header []byte) string {
	typ := http.DetectContentType(header)
	if len(header) >= 12 && bytes.Equal(header[4:8], []byte("ftyp")) {
		return "video/mp4"
	}
	if typ == "video/webm" || typ == "video/mp4" {
		return typ
	}
	return ""
}

func previewVideo(w http.ResponseWriter, r *http.Request, id string, download bool, open openPreview) error {
	window := r.Header.Get("Range")
	resp, err := open(r.Context(), r.Method, window)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// Only expose validated byte metadata; provider/signed response headers
	// and error bodies can contain the private media URL.
	safe := http.Header{}
	switch resp.StatusCode {
	case http.StatusRequestedRangeNotSatisfiable:
		t, ok := strings.CutPrefix(resp.Header.Get("Content-Range"), "bytes */")
		n, err := strconv.ParseInt(t, 10, 64)
		if !ok || err != nil || n < 0 {
			return errInvalidPreview
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", n))
		w.WriteHeader(416)
		return nil
	case http.StatusPartialContent:
		cr := resp.Header.Get("Content-Range")
		_, total, ok := strings.Cut(cr, "/")
		size, err := strconv.ParseInt(total, 10, 64)
		start, length, valid := mediaByteWindow(window, size)
		if !ok || err != nil || window == "" || !valid || size > previewVideoLimit || cr != fmt.Sprintf("bytes %d-%d/%d", start, start+length-1, size) || (resp.ContentLength >= 0 && resp.ContentLength != length) {
			return errInvalidPreview
		}
		resp.ContentLength = length
		safe.Set("Content-Range", cr)
	case http.StatusOK:
		if resp.ContentLength > previewVideoLimit || resp.ContentLength == 0 {
			return errInvalidPreview
		}
	default:
		return errInvalidPreview
	}
	typ, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if typ != "" && typ != "application/octet-stream" && typ != "video/mp4" && typ != "video/webm" {
		return errInvalidPreview
	}
	if r.Method == http.MethodGet && resp.StatusCode == http.StatusOK {
		reader := bufio.NewReader(resp.Body)
		head, err := reader.Peek(512)
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		typ = sniffPreviewVideo(head)
		resp.Body = io.NopCloser(reader)
	} else if typ == "" || typ == "application/octet-stream" {
		// A range from the middle or a HEAD cannot be sniffed directly.
		head, err := open(r.Context(), http.MethodGet, "bytes=0-511")
		if err != nil {
			return err
		}
		defer head.Body.Close()
		if head.StatusCode != 200 && head.StatusCode != 206 {
			return errInvalidPreview
		}
		b, err := io.ReadAll(io.LimitReader(head.Body, 512))
		if err != nil {
			return err
		}
		typ = sniffPreviewVideo(b)
	}
	if typ != "video/mp4" && typ != "video/webm" {
		return errInvalidPreview
	}
	if resp.ContentLength >= 0 {
		safe.Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
	}
	if resp.StatusCode == 206 || resp.Header.Get("Accept-Ranges") == "bytes" {
		safe.Set("Accept-Ranges", "bytes")
	}
	resp.Header = safe
	setPreviewDisposition(w, id, typ, download)
	if resp.ContentLength < 0 && r.Method == http.MethodGet {
		// Unknown-length transfers still have a hard cap and abort on overflow.
		w.Header().Set("Content-Type", typ)
		w.WriteHeader(resp.StatusCode)
		if _, err := io.CopyN(w, resp.Body, previewVideoLimit); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			panic(http.ErrAbortHandler)
		}
		var tail [1]byte
		if _, err := io.ReadFull(resp.Body, tail[:]); !errors.Is(err, io.EOF) {
			panic(http.ErrAbortHandler)
		}
		return nil
	}
	serveMediaResponse(w, r, resp, typ)
	return nil
}
