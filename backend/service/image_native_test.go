package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"higgsfield2api/backend/adminrepo"
)

func TestImageNativeGenerationKeepsResponseContract(t *testing.T) {
	s := newImageGatewayFixture(t, "native_image_model")
	headers := http.Header{"Content-Type": {"application/json"}, "Idempotency-Key": {"native-image"}}
	body := `{"model":"native_image_model","prompt":"a lake","size":"2K","output_format":"jpeg","resolution":"high","params":{"output_format":"webp","seed":42,"style":{"strength":0.5}}}`
	reply := s.request("POST", "/v1/images/generations", "owner-key", headers, strings.NewReader(body), 200)
	result := readImageFixtureResponse(t, reply.body)
	data, err := base64.StdEncoding.DecodeString(result.Data[0].B64)
	if err != nil {
		t.Fatal(err)
	}
	assertImageDimensions(t, data, "jpeg", 6, 4)
	params := <-s.params
	if params["model"] != "native_image_model" || params["size"] != "2K" || params["resolution"] != "high" || params["output_format"] != "webp" || params["seed"] != float64(42) {
		t.Fatalf("native fields changed: %#v", params)
	}
	if params["aspect_ratio"] != nil || params["quality"] != nil || params["background"] != nil || params["response_format"] != nil {
		t.Fatalf("injected unsupported defaults or response options: %#v", params)
	}
	s.request("POST", "/v1/images/generations", "owner-key", headers, strings.NewReader(body), 200)
	changed := strings.Replace(body, `"seed":42`, `"seed":43`, 1)
	s.request("POST", "/v1/images/generations", "owner-key", headers, strings.NewReader(changed), 409)
	if s.submissions.Load() != 1 {
		t.Fatal("native parameters were omitted from idempotency")
	}
}

func TestGPTImage26QualityWith2KSize(t *testing.T) {
	s := newImageGatewayFixture(t, "gpt_image_2_6")
	for _, tc := range []struct{ fields, quality string }{
		{`"quality":"high"`, "high"},
		{`"params":{"quality":"medium","resolution":"2k"}`, "medium"},
	} {
		body := `{"model":"gpt_image_2_6","prompt":"lake","size":"2048x1152","output_format":"png","n":1,` + tc.fields + `}`
		s.request("POST", "/v1/images/generations", "owner-key", http.Header{"Content-Type": {"application/json"}}, strings.NewReader(body), 200)
		params := <-s.params
		if params["size"] != "2048x1152" || params["resolution"] != "2k" || params["quality"] != tc.quality {
			t.Fatalf("unexpected generation parameters: %#v", params)
		}
	}
}

func TestGPTImage25WideGenerationURL(t *testing.T) {
	s := newImageGatewayFixture(t, "gpt_image_2_5")
	var wide bytes.Buffer
	if err := png.Encode(&wide, image.NewGray(image.Rect(0, 0, 2048, 1152))); err != nil {
		t.Fatal(err)
	}
	s.g.media = &http.Client{Transport: mediaTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(wide.Bytes()))}, nil
	})}
	for _, quality := range []string{"medium", "high"} {
		body := fmt.Sprintf(`{"model":"gpt_image_2_5","prompt":"生成一张古风漫画","quality":%q,"size":"2048x1152","response_format":"url"}`, quality)
		res := s.request("POST", "/v1/images/generations", "owner-key", http.Header{"Content-Type": {"application/json"}}, strings.NewReader(body), 200)
		params := <-s.params
		if _, sentSize := params["size"]; sentSize || params["resolution"] != "2k" || params["aspect_ratio"] != "16:9" || params["quality"] != quality {
			t.Fatalf("unexpected GPT Image 2.5 params: %#v", params)
		}
		link := readImageFixtureResponse(t, res.body).Data[0].URL
		resp, err := s.server.Client().Get(link)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("download: status=%d err=%v", resp.StatusCode, err)
		}
		assertImageDimensions(t, data, "png", 2048, 1152)
	}
}

func TestImageNativeJSONMediaWithoutPrompt(t *testing.T) {
	s := newImageGatewayFixture(t, "native_upscaler")
	body, err := json.Marshal(map[string]any{
		"model": "native_upscaler", "params": map[string]any{"scale": 2},
		"medias": []VideoMedia{{Role: "image", Data: s.reference}, {Role: "style_image", Data: s.reference}},
	})
	if err != nil {
		t.Fatal(err)
	}
	reply := s.request("POST", "/v1/images/generations", "owner-key", http.Header{"Content-Type": {"application/json"}}, bytes.NewReader(body), 200)
	readImageFixtureResponse(t, reply.body)
	params := <-s.params
	medias, ok := params["medias"].([]any)
	if !ok || len(medias) != 2 || params["prompt"] != nil || params["aspect_ratio"] != nil || s.uploads.Load() != 2 {
		t.Fatalf("invalid native media generation: %#v", params)
	}
	for i, role := range []string{"image", "style_image"} {
		media := medias[i].(map[string]any)
		if media["role"] != role || media["value"] != "ref" || media["data"] != nil {
			t.Fatalf("invalid uploaded media: %#v", media)
		}
	}
}

func TestImageNativeMultipartRoleFiles(t *testing.T) {
	s := newImageGatewayFixture(t, "native_image_model")
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	for key, value := range map[string]string{"model": "native_image_model", "prompt": "edit", "params": `{"seed":12,"settings":{"enabled":true}}`, "resolution": "4K"} {
		if err := w.WriteField(key, value); err != nil {
			t.Fatal(err)
		}
	}
	for _, role := range []string{"reference_image", "mask"} {
		part, err := w.CreateFormFile(role, role+".png")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(s.reference); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	s.request("POST", "/v1/images/edits", "owner-key", http.Header{"Content-Type": {w.FormDataContentType()}}, &body, 200)
	params := <-s.params
	medias, ok := params["medias"].([]any)
	if !ok || len(medias) != 2 || s.uploads.Load() != 2 || params["resolution"] != "4K" || params["seed"] != float64(12) {
		t.Fatalf("invalid edit parameters: %#v", params)
	}
}

func TestImageNativeSizeIsNotAResponseTransform(t *testing.T) {
	for _, tc := range []struct {
		name, model, fields, logSize string
		size, resolution, aspect     any
	}{
		{"new_top_level", "gpt_image_2_6", `"size":"1536x1024"`, "1536x1024", "1536x1024", "2k", nil},
		{"new_params", "gpt_image_2_6", `"params":{"size":"1024x1024","aspect_ratio":"16:9"}`, "1024x1024", "1024x1024", nil, "16:9"},
		{"2k_square", "image_2_6", `"size":"2048x2048"`, "2048x2048", "2048x2048", "2k", nil},
		{"25_portrait", "gpt_image_2_5", `"params":{"size":"1152x2048"}`, "1152x2048", nil, "2k", "9:16"},
		{"25_ultrawide", "gpt_image_2_5", `"size":"3360x1440"`, "3360x1440", nil, "4k", "21:9"},
		{"25_tier", "gpt_image_2_5", `"size":"2K","aspect_ratio":"1:1"`, "2K", nil, "2k", "1:1"},
		{"25_square", "gpt_image_2_5", `"size":"1024x1024"`, "1024x1024", nil, "1k", "1:1"},
		{"25_native", "gpt_image_2_5", `"resolution":"2k","aspect_ratio":"16:9"`, "2k · 16:9", nil, "2k", "16:9"},
		{"4k_portrait", "gpt_image_2_6", `"params":{"size":"1440x2560"}`, "1440x2560", "1440x2560", "4k", nil},
		{"size_tier", "gpt_image_2_6", `"size":"2K","aspect_ratio":"1:1"`, "2K", nil, "2k", "1:1"},
		{"explicit_tier", "gpt_image_2_6", `"size":"2048x2048","resolution":"4K"`, "2048x2048", "2048x2048", "4k", nil},
		{"legacy_native", "gpt_image_2", `"params":{"size":"1536x1024"}`, "1536x1024", "1536x1024", nil, nil},
		{"explicit_auto", "gpt_image_2_6", `"params":{"size":"auto"}`, "auto", "auto", nil, nil},
		{"resolution_ratio", "native_image_model", `"params":{"resolution":"2K","aspect_ratio":"1:1"}`, "2K · 1:1", nil, "2K", "1:1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstreamModel := tc.model
			if tc.model == "image_2_6" {
				upstreamModel = "gpt_image_2_6"
			}
			s := newImageGatewayFixture(t, upstreamModel)
			body := `{"model":"` + tc.model + `","prompt":"lake","output_format":"png",` + tc.fields + `}`
			reply := s.request("POST", "/v1/images/generations", "owner-key", http.Header{"Content-Type": {"application/json"}}, strings.NewReader(body), 200)
			result := readImageFixtureResponse(t, reply.body)
			data, err := base64.StdEncoding.DecodeString(result.Data[0].B64)
			if err != nil {
				t.Fatal(err)
			}
			assertImageDimensions(t, data, "png", 6, 4)
			params := <-s.params
			if params["size"] != tc.size || params["resolution"] != tc.resolution || params["aspect_ratio"] != tc.aspect {
				t.Fatalf("incorrect upstream dimensions: %#v", params)
			}
			ctx := context.Background()
			repo, err := adminrepo.Open(ctx, s.g.store.db)
			if err != nil {
				t.Fatal(err)
			}
			page, err := repo.Jobs(ctx, adminrepo.Filters{Kind: "image", Page: 1, Limit: 1})
			if err != nil || len(page.Items) != 1 || page.Items[0].Size != tc.logSize {
				t.Fatalf("console size: got %+v, %v; want %q", page, err, tc.logSize)
			}
		})
	}
}

func TestImageNativeMultipartPreservesRepeatedFilesAndMediaTypes(t *testing.T) {
	s := newImageGatewayFixture(t, "native_image_model")
	var animation bytes.Buffer
	frame := image.NewPaletted(image.Rect(0, 0, 2, 2), color.Palette{color.Black, color.White})
	if err := gif.EncodeAll(&animation, &gif.GIF{Image: []*image.Paletted{frame, frame}, Delay: []int{2, 3}}); err != nil {
		t.Fatal(err)
	}
	refs := []VideoMedia{
		{Role: "image[]", Data: s.reference},
		{Role: "image[]", Data: animation.Bytes()},
		{Role: "video_references", Data: nativeTestMP4("isom", 3)},
		{Role: "audio_references", Data: nativeTestMP4("M4A ", 3)},
		{Role: "image", Data: append(append([]byte(nil), s.reference...), 1)},
	}
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	_ = w.WriteField("model", "native_image_model")
	for _, ref := range refs {
		part, err := w.CreateFormFile(ref.Role, "input.bin")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(ref.Data); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	s.request("POST", "/v1/images/edits", "owner-key", http.Header{"Content-Type": {w.FormDataContentType()}}, &body, 200)
	params := <-s.params
	medias, ok := params["medias"].([]any)
	if !ok || len(medias) != len(refs) || s.uploads.Load() != int32(len(refs)) {
		t.Fatalf("lost native files: %#v", params)
	}
	for i, ref := range refs {
		got, ok := medias[i].(map[string]any)
		if !ok || got["role"] != strings.TrimSuffix(ref.Role, "[]") || !bytes.Equal(<-s.uploaded, ref.Data) {
			t.Fatalf("changed file order or content at %d: %#v", i, got)
		}
		info, err := mediaMetadata(ref.Data)
		if err != nil || <-s.confirmed != info.Kind {
			t.Fatalf("incorrect media confirmation at %d: %v", i, err)
		}
	}
}

func TestImageNativeSingleLargeFileUsesMediaLimits(t *testing.T) {
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	_ = w.WriteField("model", "native_image_model")
	part, err := w.CreateFormFile("image", "large.mp4")
	if err != nil {
		t.Fatal(err)
	}
	data := append(nativeTestMP4("isom", 4), make([]byte, maxImage)...)
	_, _ = part.Write(data)
	_ = w.Close()
	r := httptest.NewRequest("POST", "/v1/images/edits", &body)
	r.Header.Set("Content-Type", w.FormDataContentType())
	f, legacy, err := readImageEdit(httptest.NewRecorder(), r)
	if err != nil || len(legacy) != 0 || len(f.Medias) != 1 || !bytes.Equal(f.Medias[0].Data, data) {
		t.Fatalf("native image file retained legacy 10 MiB limit: %v", err)
	}
	if err := validateImageReferences(r, legacy, f.Medias); err != nil {
		t.Fatal(err)
	}
}

func TestImageEditMultipartTextBudget(t *testing.T) {
	for _, tc := range []struct {
		name, expected string
		fields         int
		key, value     string
	}{
		{"field_count", "Too many", maxNativeFormFields + 1, "field", "a"},
		{"key_bytes", "field names", 1, strings.Repeat("x", maxNativeKeyBytes+1), "a"},
		{"total_text", "too large", 6, "field", strings.Repeat("x", 100<<10)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body bytes.Buffer
			w := multipart.NewWriter(&body)
			for i := 0; i < tc.fields; i++ {
				_ = w.WriteField(fmt.Sprintf("%s%d", tc.key, i), tc.value)
			}
			_ = w.Close()
			r := httptest.NewRequest("POST", "/v1/images/edits", &body)
			r.Header.Set("Content-Type", w.FormDataContentType())
			if _, _, err := readImageEdit(httptest.NewRecorder(), r); err == nil || !strings.Contains(err.Error(), tc.expected) {
				t.Fatalf("missing multipart budget: %v", err)
			}
		})
	}
}

func TestImageNativeRejectsControlFieldsAndAmbiguity(t *testing.T) {
	s := newImageGatewayFixture(t)
	for _, body := range []string{
		`{"prompt":"lake","use_unlim":true}`,
		`{"prompt":"lake","params":{"trial_only":false}}`,
		`{"prompt":"lake","params":{"workspace_id":"other"}}`,
		`{"prompt":"lake","params":{"count":2}}`,
		`{"prompt":"lake","params":{"batch_size":2}}`,
		`{"prompt":"lake","params":{"stream":true}}`,
		`{"prompt":"lake","params":{"settings":{"owner_id":"other"}}}`,
		`{"model":"gpt_image_2","prompt":"lake","params":{"model":"other"}}`,
		`{"prompt":"lake","seed":1,"params":{"seed":2}}`,
		`{"prompt":"lake","params":{"seed":1,"seed":2}}`,
		`{"prompt":"lake","size":"1024x1024","aspect_ratio":"16:9"}`,
		`{"model":"gpt_image_2_6","prompt":"lake","size":"2K","resolution":"1k"}`,
		`{"model":"gpt_image_2_5","prompt":"lake","size":"2048x1152","aspect_ratio":"1:1"}`,
		`{"model":"gpt_image_2_5","prompt":"lake","size":"2048x1152","resolution":"1k"}`,
		`{"model":"gpt_image_2_5","prompt":"lake","size":"1200x8000"}`,
		`{"model":"gpt_image_2_5","prompt":"lake","size":"1234x777"}`,
		`{"prompt":"lake","medias":[{"role":"image","value":"foreign-id"}]}`,
		`{"prompt":"lake","output_format":"png","params":{"output_format":"svg"}}`,
	} {
		s.request("POST", "/v1/images/generations", "owner-key", http.Header{"Content-Type": {"application/json"}}, strings.NewReader(body), 400)
	}
	if s.submissions.Load() != 0 || s.uploads.Load() != 0 {
		t.Fatal("invalid request reached upstream")
	}
}

func TestImageNativeArtifactsPreserveBytesAndArchiveMIME(t *testing.T) {
	var animation bytes.Buffer
	palette := color.Palette{color.Black, color.White}
	frame := image.NewPaletted(image.Rect(0, 0, 2, 2), palette)
	if err := gif.EncodeAll(&animation, &gif.GIF{Image: []*image.Paletted{frame, frame}, Delay: []int{2, 3}}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		format, mime string
		data         []byte
	}{
		{"gif", "image/gif", animation.Bytes()},
		{"svg", "image/svg+xml", []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="20" height="20"><rect width="20" height="20" fill="red"/><script>alert('upstream')</script></svg>`)},
	} {
		t.Run(tc.format, func(t *testing.T) {
			s := newImageGatewayFixture(t, "native_image_model")
			if _, err := s.g.store.db.Exec("UPDATE media_settings SET proxy_images=1"); err != nil {
				t.Fatal(err)
			}
			s.g.media = &http.Client{Transport: mediaTransport(func(*http.Request) (*http.Response, error) {
				// Provider metadata is deliberately incorrect; bytes determine MIME.
				return &http.Response{StatusCode: 200, ContentLength: int64(len(tc.data)), Header: http.Header{"Content-Type": {"image/png"}}, Body: io.NopCloser(bytes.NewReader(tc.data))}, nil
			})}
			ctx, stop := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { defer close(done); s.g.archiveWorker(ctx, false) }()
			defer func() { stop(); <-done }()
			headers := http.Header{"Content-Type": {"application/json"}, "Idempotency-Key": {"native-" + tc.format}}
			body := `{"model":"native_image_model","params":{"output_format":"` + tc.format + `"}}`
			reply := s.request("POST", "/v1/images/generations", "owner-key", headers, strings.NewReader(body), 200)
			var result struct {
				Data []struct {
					B64  string `json:"b64_json"`
					MIME string `json:"mime_type"`
				}
			}
			if err := json.Unmarshal(reply.body, &result); err != nil || len(result.Data) != 1 {
				t.Fatalf("invalid native response: %v", err)
			}
			data, err := base64.StdEncoding.DecodeString(result.Data[0].B64)
			if err != nil || !bytes.Equal(data, tc.data) || result.Data[0].MIME != tc.mime {
				t.Fatalf("native artifact changed: mime=%q err=%v", result.Data[0].MIME, err)
			}
			s.g.media = &http.Client{Transport: mediaTransport(func(*http.Request) (*http.Response, error) {
				t.Error("archived native artifact contacted upstream")
				return nil, errors.New("expired source")
			})}
			body = strings.TrimSuffix(body, "}") + `,"response_format":"url"}`
			link := readImageFixtureResponse(t, s.request("POST", "/v1/images/generations", "owner-key", headers, strings.NewReader(body), 200).body).Data[0].URL
			resp, err := s.server.Client().Get(link)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			data, err = io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != 200 || resp.Header.Get("Content-Type") != tc.mime || !bytes.Equal(data, tc.data) {
				t.Fatalf("bad native download: status=%d mime=%s err=%v", resp.StatusCode, resp.Header.Get("Content-Type"), err)
			}
			if tc.format == "svg" && (!strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment;") || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "sandbox")) {
				t.Fatal("SVG was not isolated from the gateway origin")
			}
			if s.submissions.Load() != 1 {
				t.Fatal("native URL replay created another billable job")
			}
		})
	}
}

func TestImageNativeSVGValidationAndSharedDownloadSafety(t *testing.T) {
	for _, data := range []string{`<html><script>alert(1)</script></html>`, `<svg/><svg/>`, `<!DOCTYPE svg SYSTEM "https://outside.invalid/x"><svg/>`, `<svg>`} {
		if typ, err := imageAssetType(strings.NewReader(data)); err == nil {
			t.Fatalf("accepted non-image %q as %q", data, typ)
		}
	}
	data := `<svg xmlns="http://www.w3.org/2000/svg"/>`
	r := httptest.NewRequest("GET", "/v1/media/test/content", nil)
	w := httptest.NewRecorder()
	serveMediaResponse(w, r, &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(data))}, "image/svg+xml")
	if w.Body.String() != data || !strings.HasPrefix(w.Header().Get("Content-Disposition"), "attachment;") || !strings.Contains(w.Header().Get("Content-Security-Policy"), "sandbox") {
		t.Fatal("shared SVG lacks safe download headers")
	}
	w = httptest.NewRecorder()
	setPreviewDisposition(w, "test", "image/svg+xml", false)
	if !strings.HasPrefix(w.Header().Get("Content-Disposition"), "attachment;") {
		t.Fatal("admin SVG preview was served inline")
	}
}

func TestImageNativeRejectsCorruptJSONImageBeforeUpload(t *testing.T) {
	s := newImageGatewayFixture(t)
	body, err := json.Marshal(map[string]any{"prompt": "lake", "medias": []VideoMedia{{Role: "image", Data: s.reference[:len(s.reference)-12]}}})
	if err != nil {
		t.Fatal(err)
	}
	s.request("POST", "/v1/images/generations", "owner-key", http.Header{"Content-Type": {"application/json"}}, bytes.NewReader(body), 400)
	if s.uploads.Load() != 0 || s.submissions.Load() != 0 {
		t.Fatal("corrupt media reached upstream")
	}
}

func TestImageNativeFormRejectsDuplicateNestedFields(t *testing.T) {
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	_ = w.WriteField("params", `{"settings":{"seed":1,"seed":2}}`)
	_ = w.Close()
	r := httptest.NewRequest("POST", "/v1/images/edits", &body)
	r.Header.Set("Content-Type", w.FormDataContentType())
	if _, _, err := readImageEdit(httptest.NewRecorder(), r); err == nil {
		t.Fatal("accepted ambiguous nested parameters")
	}
}
