package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

// The upper bound applies to downloads, transformations and slower base64
// responses together; generation and status polling use separate limits.
var imageDeliverySlots = make(chan struct{}, 2)

const maxImageDownload = 32 << 20

func imageSignature(key [32]byte, owner, id string, o imageOutput, expires int64) []byte {
	h := hmac.New(sha256.New, key[:])
	fmt.Fprintf(h, "h2api-image-v1\n%s\n%s\n%s\n%d\n%d", owner, id, o.format, o.compression, expires)
	return h.Sum(nil)
}

func imageDownloadURL(r *http.Request, owner, id string, o imageOutput, expires int64, key [32]byte, configured string) string {
	values := url.Values{"project": {owner}, "expires": {strconv.FormatInt(expires, 10)}, "format": {o.format}, "compression": {strconv.Itoa(o.compression)}, "sig": {hex.EncodeToString(imageSignature(key, owner, id, o, expires))}}
	u := url.URL{Path: "/v1/images/" + id + "/content", RawQuery: values.Encode()}
	return shareOrigin(r, configured) + u.String()
}

func (g *gateway) imageResponseURL(r *http.Request, j Job, o imageOutput) (string, error) {
	a, err := g.store.awaitMedia(r.Context(), j, 90*time.Second)
	if err != nil {
		return "", err
	}
	if a.Status == "ready" && a.Backend == "s3" {
		p, err := g.store.mediaStorageProfile(r.Context(), a.profileID)
		if err != nil {
			return "", err
		}
		if original := objectPublicURL(p, a.key); original != "" {
			// formatImage preserves an original PNG byte-for-byte without a resize.
			if o.format == "native" || (o.format == "png" && a.mime == "image/png" && (j.Size == "" || j.Size == "auto")) {
				return original, nil
			}
			return g.publicImageVariant(r.Context(), p, a.key, j, o)
		}
	}
	settings, err := g.store.mediaSettings(r.Context())
	if err != nil {
		return "", err
	}
	exp := time.Now().Add(time.Hour).Unix()
	return imageDownloadURL(r, j.OwnerID, j.ID, o, exp, sha256.Sum256([]byte(bearer(r))), settings.PublicBaseURL), nil
}

// Serialize cache misses for the same immutable object, including concurrent
// idempotent replays. A fixed set of locks avoids retaining per-job state.
var imageVariantLocks = func() (locks [64]chan struct{}) {
	for i := range locks {
		locks[i] = make(chan struct{}, 1)
	}
	return locks
}()

func imageVariantKey(original, size string, o imageOutput) (string, byte) {
	digest := sha256.Sum256([]byte(fmt.Sprintf("v1\n%s\n%s\n%s\n%d", original, size, o.format, o.compression)))
	return fmt.Sprintf("image/variants/%x%s", digest, imageAssetExtension("image/"+o.format)), digest[0]
}

func (g *gateway) publicImageVariant(parent context.Context, p mediaStorageProfile, original string, j Job, o imageOutput) (string, error) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()
	typ := "image/" + o.format
	key, stripe := imageVariantKey(original, j.Size, o)
	link := objectPublicURL(p, key)
	lock := imageVariantLocks[int(stripe)%len(imageVariantLocks)]
	select {
	case lock <- struct{}{}:
		defer func() { <-lock }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	cached, err := openMedia(ctx, p, "", key, http.MethodHead, "")
	if err == nil {
		cached.Body.Close()
		if cached.ContentLength > 0 {
			return link, nil
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	select {
	case imageDeliverySlots <- struct{}{}:
		defer func() { <-imageDeliverySlots }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	resp, err := openMedia(ctx, p, "", original, http.MethodGet, "")
	if err != nil {
		return "", err
	}
	data, err := readImageResponse(resp)
	if err != nil {
		return "", err
	}
	data, err = formatImage(data, j.Size, o)
	if err != nil {
		return "", err
	}
	err = g.store.writeJobMedia(ctx, j, p, key, func(upload context.Context) error {
		return putS3Media(upload, p, key, bytes.NewReader(data), typ, int64(len(data)))
	})
	if err != nil {
		return "", err
	}
	return link, nil
}

func (g *gateway) imageContent(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	id := r.PathValue("id")
	owner := query.Get("project")
	exp, expErr := strconv.ParseInt(query.Get("expires"), 10, 64)
	sig, sigErr := hex.DecodeString(query.Get("sig"))
	comp, compErr := strconv.Atoi(query.Get("compression"))
	o := imageOutput{response: "url", format: query.Get("format"), compression: comp}
	allowed := false
	if expErr == nil && exp > time.Now().Unix() && sigErr == nil && len(sig) == sha256.Size && compErr == nil && comp >= 0 && comp <= 100 && (o.format == "png" || o.format == "jpeg" || o.format == "native") {
		for key, p := range g.projects {
			if p.ID == owner && hmac.Equal(sig, imageSignature(key, owner, id, o, exp)) {
				allowed = true
				break
			}
		}
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if !allowed {
		apiError(w, 403, "invalid_image_url", "The image URL is invalid or has expired.")
		return
	}
	j, err := g.store.Get(r.Context(), owner, id)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (j.Kind != "image" || j.Status != "completed")) {
		apiError(w, 404, "image_not_found", "Image not found.")
		return
	}
	if err != nil {
		apiError(w, 500, "internal_error", "Could not retrieve the image record.")
		return
	}
	g.writeImageAsset(w, r, j, o)
}

func (g *gateway) downloadImage(r *http.Request, j Job) ([]byte, error) {
	// Always fetch a complete asset using GET, including for an incoming POST
	// (generation) or HEAD. No caller headers or credentials go to the CDN.
	a, err := g.store.awaitMedia(r.Context(), j, 90*time.Second)
	if err != nil {
		return nil, err
	}
	var resp *http.Response
	if a.Status == "ready" {
		resp, err = g.storeResponse(r.Context(), a, http.MethodGet, "")
	} else {
		resp, err = g.fetchCompletedAsset(r.Context(), j, http.MethodGet, "")
	}
	if err != nil {
		return nil, err
	}
	return readImageResponse(resp)
}

func readImageResponse(resp *http.Response) ([]byte, error) {
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength > maxImageDownload {
		return nil, errors.New("image unavailable")
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxImageDownload+1))
	if err != nil || len(b) > maxImageDownload {
		return nil, errors.New("incomplete or oversized image")
	}
	return b, nil
}

type boundedImageBuffer struct{ buf bytes.Buffer }

func (w *boundedImageBuffer) Write(p []byte) (int, error) {
	if len(p) > maxImageDownload-w.buf.Len() {
		return 0, errors.New("encoded image exceeds size limit")
	}
	return w.buf.Write(p)
}

func formatImage(b []byte, size string, o imageOutput) ([]byte, error) {
	cfg, format, err := imageConfig(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	width, height := cfg.Width, cfg.Height
	if size != "" && size != "auto" {
		left, right, ok := strings.Cut(size, "x")
		width, err = strconv.Atoi(left)
		if !ok || err != nil {
			return nil, errors.New("invalid stored image size")
		}
		height, err = strconv.Atoi(right)
		if err != nil || width < 1 || height < 1 || width > 1536 || height > 1536 {
			return nil, errors.New("invalid stored image size")
		}
	}
	img, _, err := image.Decode(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	if format == "png" && o.format == "png" && width == cfg.Width && height == cfg.Height {
		return b, nil
	}
	bounds := image.Rect(0, 0, width, height)
	if width != cfg.Width || height != cfg.Height {
		// MCP delivers its native grid for the requested aspect ratio. Center crop
		// any grid rounding before resampling to the exact requested dimensions.
		src := img.Bounds()
		sw, sh := src.Dx(), src.Dy()
		if sw*height > sh*width {
			crop := max(1, sh*width/height)
			src.Min.X += (sw - crop) / 2
			src.Max.X = src.Min.X + crop
		} else if sw*height < sh*width {
			crop := max(1, sw*height/width)
			src.Min.Y += (sh - crop) / 2
			src.Max.Y = src.Min.Y + crop
		}
		dst := image.NewRGBA(bounds)
		draw.ApproxBiLinear.Scale(dst, bounds, img, src, draw.Src, nil)
		img = dst
	}
	var out boundedImageBuffer
	if o.format == "jpeg" {
		if solid, ok := img.(interface{ Opaque() bool }); !ok || !solid.Opaque() {
			dst := image.NewRGBA(bounds)
			draw.Draw(dst, bounds, image.NewUniform(color.White), image.Point{}, draw.Src)
			draw.Draw(dst, bounds, img, img.Bounds().Min, draw.Over)
			img = dst
		}
		err = jpeg.Encode(&out, img, &jpeg.Options{Quality: max(1, o.compression)})
	} else {
		err = png.Encode(&out, img)
	}
	if err != nil {
		return nil, err
	}
	return out.buf.Bytes(), nil
}

func (g *gateway) writeImageAsset(w http.ResponseWriter, r *http.Request, j Job, o imageOutput) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	r = r.WithContext(ctx)
	select {
	case imageDeliverySlots <- struct{}{}:
		defer func() { <-imageDeliverySlots }()
	case <-ctx.Done():
		w.Header().Set("x-should-retry", "false")
		apiError(w, 504, "image_delivery_timeout", "Timed out waiting to deliver the completed image.")
		return
	}
	b, err := g.downloadImage(r, j)
	typ := "image/" + o.format
	if err == nil {
		if o.format == "native" {
			typ, err = imageAssetType(bytes.NewReader(b))
		} else {
			b, err = formatImage(b, j.Size, o)
		}
	}
	if errors.Is(err, errMediaPending) || errors.Is(err, errMediaRetrying) {
		archiveResponseError(w, err)
		return
	}
	if err != nil {
		w.Header().Set("x-should-retry", "false")
		apiError(w, 502, "image_delivery_failed", "Could not retrieve or encode the completed image. Use the original Idempotency-Key to retrieve it again.")
		return
	}
	// Keep a stalled download from holding a delivery slot indefinitely.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(2 * time.Minute))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if o.response == "b64_json" {
		w.Header().Set("Content-Type", "application/json")
		if exchange, ok := w.(*submissionWriter); ok {
			exchange.imageResponse(j.CreatedAt, typ, len(b), o.format == "native")
		}
		// Stream the base64 payload to avoid allocating a second full-size JSON body.
		metadata := ""
		if o.format == "native" {
			metadata = fmt.Sprintf(`"mime_type":%q,`, typ)
		}
		if _, err := fmt.Fprintf(w, `{"created":%d,"data":[{%s"b64_json":"`, j.CreatedAt, metadata); err != nil {
			return
		}
		enc := base64.NewEncoder(base64.StdEncoding, w)
		if _, err := enc.Write(b); err != nil {
			return
		}
		if err := enc.Close(); err != nil {
			return
		}
		_, _ = io.WriteString(w, `"}]}`)
		return
	}
	setImageDownloadSafety(w, typ, j.ID)
	w.Header().Set("Content-Type", typ)
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	if r.Method != http.MethodHead {
		_, _ = w.Write(b)
	}
}
