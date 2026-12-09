package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type imageFields struct {
	Model             string `json:"model"`
	Prompt            string `json:"prompt"`
	Size              string `json:"size"`
	Quality           string `json:"quality"`
	Background        string `json:"background"`
	N                 *int   `json:"n"`
	ResponseFormat    string `json:"response_format"`
	OutputFormat      string `json:"output_format"`
	OutputCompression *int   `json:"output_compression"`
	Stream            bool   `json:"stream"`
	PartialImages     int    `json:"partial_images"`
	User              string `json:"user"`
}

type imageOutput struct {
	response    string
	format      string
	compression int
}

func (f imageFields) output() (imageOutput, error) {
	o := imageOutput{response: f.ResponseFormat, format: f.OutputFormat, compression: 100}
	if o.response == "" {
		o.response = "b64_json"
	}
	if o.format == "" {
		o.format = "png"
	}
	switch {
	case f.N != nil && *f.N != 1:
		return o, errors.New("n must be 1.")
	case f.Stream || f.PartialImages != 0:
		return o, errors.New("Only non-streaming image responses are supported.")
	case o.response != "b64_json" && o.response != "url":
		return o, errors.New("response_format must be b64_json or url.")
	case o.format != "png" && o.format != "jpeg":
		return o, errors.New("output_format must be png or jpeg.")
	}
	if f.OutputCompression != nil {
		if o.format != "jpeg" || *f.OutputCompression < 0 || *f.OutputCompression > 100 {
			return o, errors.New("output_compression requires jpeg and must be an integer from 0 to 100.")
		}
		o.compression = *f.OutputCompression
	}
	return o, nil
}

var imageValidationSlots = make(chan struct{}, 2)

// Multipart fields use the same types and validation as JSON generation requests.
func readImageEdit(w http.ResponseWriter, r *http.Request) (imageFields, []byte, error) {
	var f imageFields
	r.Body = http.MaxBytesReader(w, r.Body, maxImage+(128<<10))
	mr, err := r.MultipartReader()
	if err != nil {
		return f, nil, errors.New("Image edits require multipart/form-data.")
	}
	fields := make(map[string]any)
	var ref []byte
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return f, nil, errors.New("Invalid or oversized multipart request.")
		}
		name := part.FormName()
		if name == "image" || name == "image[]" {
			if ref != nil || part.FileName() == "" {
				return f, nil, errors.New("Upload exactly one image file using image or image[].")
			}
			ref, err = io.ReadAll(io.LimitReader(part, maxImage+1))
			if err != nil || len(ref) == 0 || len(ref) > maxImage {
				return f, nil, errors.New("Upload a nonempty image of at most 10 MiB.")
			}
			continue
		}
		if _, seen := fields[name]; seen || part.FileName() != "" {
			return f, nil, errors.New("Duplicate or unsupported image edit field.")
		}
		raw, err := io.ReadAll(io.LimitReader(part, 128<<10))
		if err != nil || len(raw) >= 128<<10 {
			return f, nil, errors.New("Image edit field is too large.")
		}
		v := string(raw)
		switch name {
		case "model", "prompt", "size", "quality", "background", "output_format", "response_format", "user":
			fields[name] = v
		case "n", "output_compression", "partial_images":
			n, err := strconv.Atoi(v)
			if err != nil {
				return f, nil, fmt.Errorf("%s must be an integer.", name)
			}
			fields[name] = n
		case "stream":
			if v != "true" && v != "false" {
				return f, nil, errors.New("stream must be true or false.")
			}
			fields[name] = v == "true"
		default:
			return f, nil, errors.New("Unsupported image edit field.")
		}
	}
	if ref == nil {
		return f, nil, errors.New("An image file is required for edits.")
	}
	if _, _, err := imageConfig(bytes.NewReader(ref)); err != nil {
		return f, nil, errors.New("Upload a valid PNG, JPEG, or WebP image within the supported dimensions.")
	}
	// A valid header can precede a truncated payload. Check the entire
	// reference before reserving an account or contacting the upload tool.
	select {
	case imageValidationSlots <- struct{}{}:
		defer func() { <-imageValidationSlots }()
	case <-r.Context().Done():
		return f, nil, r.Context().Err()
	}
	if _, _, err := image.Decode(bytes.NewReader(ref)); err != nil {
		return f, nil, errors.New("The reference image could not be decoded.")
	}
	raw, err := json.Marshal(fields)
	if err == nil {
		err = json.Unmarshal(raw, &f)
	}
	return f, ref, err
}

func (g *gateway) createImage(w http.ResponseWriter, r *http.Request, p project) {
	var f imageFields
	ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || ct != "application/json" {
		apiError(w, 400, "invalid_request_error", "Image generations require application/json.")
		return
	}
	if err := decodeJSON(http.MaxBytesReader(w, r.Body, 128<<10), &f); err != nil {
		apiError(w, 400, "invalid_request_error", "Invalid image generation JSON or unsupported field.")
		return
	}
	g.respondImage(w, r, p, f, nil)
}

func (g *gateway) editImage(w http.ResponseWriter, r *http.Request, p project) {
	f, ref, err := readImageEdit(w, r)
	if err != nil {
		apiError(w, 400, "invalid_request_error", err.Error())
		return
	}
	g.respondImage(w, r, p, f, ref)
}

func (g *gateway) respondImage(w http.ResponseWriter, r *http.Request, p project, f imageFields, ref []byte) {
	strict, err := unlimitedOnly(r.Header)
	if err != nil {
		apiError(w, 400, "invalid_billing_mode", err.Error())
		return
	}
	o, err := f.output()
	if err != nil {
		apiError(w, 400, "invalid_request_error", err.Error())
		return
	}
	in := imageInput{Model: f.Model, Prompt: f.Prompt, Size: f.Size, Quality: f.Quality, Background: f.Background, Reference: ref, UnlimitedOnly: strict}
	if err := in.validate(); err != nil {
		apiError(w, 400, "invalid_request_error", err.Error())
		return
	}
	idem := r.Header.Get("Idempotency-Key")
	if len(r.Header.Values("Idempotency-Key")) > 1 || len(idem) > 200 || strings.ContainsAny(idem, "\r\n") {
		apiError(w, 400, "invalid_request_error", "Invalid Idempotency-Key.")
		return
	}
	j, err := g.generateImage(r.Context(), p, in, idem)
	if strict && g.rejectUnavailableUnlimited(w, r, in.Model, err) {
		return
	}
	if j.ID != "" {
		w.Header().Set("X-Request-ID", j.ID)
		if err != nil {
			w.Header().Set("x-should-retry", "false")
		}
	}
	if err != nil {
		writeImageJobError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	if o.response == "url" {
		if _, err := g.store.awaitMedia(r.Context(), j, 90*time.Second); err != nil {
			archiveResponseError(w, err)
			return
		}
		settings, err := g.store.mediaSettings(r.Context())
		if err != nil {
			archiveResponseError(w, err)
			return
		}
		exp := time.Now().Add(time.Hour).Unix()
		link := imageDownloadURL(r, p.ID, j.ID, o, exp, sha256.Sum256([]byte(bearer(r))), settings.PublicBaseURL)
		writeJSON(w, 200, map[string]any{"created": j.CreatedAt, "data": []map[string]string{{"url": link}}})
		return
	}
	g.writeImageAsset(w, r, j, o)
}

// Reject invalid and oversized rasters before decoding their full pixel buffer.
func imageConfig(r io.Reader) (image.Config, string, error) {
	c, format, err := image.DecodeConfig(r)
	if err != nil || (format != "png" && format != "jpeg" && format != "webp") || c.Width <= 0 || c.Height <= 0 || c.Width > 8192 || c.Height > 8192 || int64(c.Width)*int64(c.Height) > 4096*4096 {
		return image.Config{}, "", errors.New("invalid or oversized image")
	}
	return c, format, nil
}
