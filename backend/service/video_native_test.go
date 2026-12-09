package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func readNativeVideoFixture(t *testing.T, body string) (input, error) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/v1/videos", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	return readInput(httptest.NewRecorder(), r)
}

func TestNativeVideoParamsAndLegacyDigest(t *testing.T) {
	p, err := readNativeVideoFixture(t, `{"params":{"model":"future-video","prompt":"hello","duration":6.5,"aspect_ratio":"2:3","resolution":"4k","mode":"edit","seed":9007199254740993,"options":{"motion":0.25},"count":1}}`)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.validate(); err != nil {
		t.Fatal(err)
	}
	if p.Model != "future-video" || p.Seconds != "" || p.Size != "" || p.Params["seed"] != json.Number("9007199254740993") {
		t.Fatalf("native fields changed: %+v", p)
	}
	p, err = readNativeVideoFixture(t, `{"model":"seedance_2_5","prompt":"hello"}`)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.validate(); err != nil {
		t.Fatal(err)
	}
	type oldInput struct {
		Model         string `json:"model"`
		Prompt        string `json:"prompt"`
		Seconds       string `json:"seconds"`
		Size          string `json:"size"`
		Reference     []byte `json:"reference,omitempty"`
		UnlimitedOnly bool   `json:"unlimited_only,omitempty"`
	}
	old := oldInput{Model: "seedance_2_5", Prompt: "hello", Seconds: "4", Size: "1280x720"}
	before, _ := generationDigest(old)
	after, _ := generationDigest(p)
	if before != after {
		t.Fatal("legacy idempotency digest changed")
	}
}

func TestNativeVideoRejectsControlAndDuplicateFields(t *testing.T) {
	for _, body := range []string{
		`{"model":"seedance_2_5","model":"different","prompt":"x"}`,
		`{"model":"seedance_2_5","params":{"model":"different"},"prompt":"x"}`,
		`{"params":{"mode":"one","mode":"two"}}`,
		`{"params":{"options":{"seed":1,"seed":2}}}`,
		`{"prompt":"x","use_unlim":true}`,
		`{"prompt":"x","params":{"use_unlim":false}}`,
		`{"prompt":"x","params":{"options":{"workspace_id":"another"}}}`,
		`{"prompt":"x","trial_only":true}`,
		`{"prompt":"x","draft_upstream_id":"other-job"}`,
		`{"prompt":"x","count":2}`,
		`{"prompt":"x","params":{"batch_size":2}}`,
		`{"prompt":"x","params":{"use_free_gens":true}}`,
		`{"prompt":"x","params":{"max_credits":1}}`,
		`{"prompt":"x","params":{"options":{"ref":"sandbox:private"}}}`,
		`{"prompt":"x","params":{"draft":{}}}`,
		`{"prompt":"x","medias":[{"role":"start_image","url":"https://example.test/image.png"}]}`,
		`{"prompt":"x","medias":[{"role":"start_image","data":"https://example.test/image.png"}]}`,
		`{"prompt":"x","params":{"video_references":["foreign-media"]}}`,
	} {
		if _, err := readNativeVideoFixture(t, body); err == nil {
			t.Fatalf("accepted %s", body)
		}
	}
	for _, body := range []string{
		`{"model":"new_model"}`,
		`{"model":"seedance_2_5","params":{"mode":"edit"}}`,
		`{"model":"seedance_2_5","params":{"draft_job_id":"video_local"}}`,
	} {
		p, err := readNativeVideoFixture(t, body)
		if err != nil {
			t.Fatal(err)
		}
		if err = p.validate(); err != nil {
			t.Fatal(body, err)
		}
		if p.Seconds != "" || p.Size != "" {
			t.Fatal("injected unknown model/mode defaults", p)
		}
	}
}

func nativeTestMP4(brand string, seconds uint32) []byte {
	atom := func(kind string, body []byte) []byte {
		out := make([]byte, 8+len(body))
		binary.BigEndian.PutUint32(out, uint32(len(out)))
		copy(out[4:], kind)
		copy(out[8:], body)
		return out
	}
	ftyp := append([]byte(brand), 0, 0, 0, 0)
	ftyp = append(ftyp, []byte("isom")...)
	mvhd := make([]byte, 100)
	binary.BigEndian.PutUint32(mvhd[12:], 1000)
	binary.BigEndian.PutUint32(mvhd[16:], seconds*1000)
	tkhd := make([]byte, 84)
	binary.BigEndian.PutUint32(tkhd[76:], 1280<<16)
	binary.BigEndian.PutUint32(tkhd[80:], 720<<16)
	moov := append(atom("mvhd", mvhd), atom("trak", atom("tkhd", tkhd))...)
	return append(atom("ftyp", ftyp), atom("moov", moov)...)
}

func TestNativeMediaMetadataAndFormOrder(t *testing.T) {
	for _, brand := range []string{"isom", "qt  ", "M4A "} {
		data := nativeTestMP4(brand, 7)
		uploadInfo, err := mediaTypeOf(data)
		if err != nil || uploadInfo.Duration != 0 || uploadInfo.Width != 0 || uploadInfo.Height != 0 {
			t.Fatalf("upload type detection read container metadata: %+v %v", uploadInfo, err)
		}
		info, err := mediaMetadata(data)
		if err != nil || info.Duration != 7 || info.Width != 1280 || info.Height != 720 {
			t.Fatalf("metadata %s: %+v %v", brand, info, err)
		}
		if brand == "M4A " && info.Kind != "audio" {
			t.Fatal(info)
		}
	}
	var frame bytes.Buffer
	if err := png.Encode(&frame, image.NewGray(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	png := frame.Bytes()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	_ = form.WriteField("model", "new_video")
	_ = form.WriteField("params", `{"mode":"omni_reference","seed":9007199254740993}`)
	roles := []string{"image_references", "video_references", "image_references", "audio_references"}
	payloads := [][]byte{png, nativeTestMP4("isom", 5), append(png, '2'), []byte("ID3\x04\x00\x00\x00\x00\x00\x00audio")}
	for i, role := range roles {
		part, _ := form.CreateFormFile(role, "reference.bin")
		_, _ = part.Write(payloads[i])
	}
	legacy, _ := form.CreateFormFile("input_reference", "first.png")
	_, _ = legacy.Write(png)
	_ = form.Close()
	r := httptest.NewRequest(http.MethodPost, "/v1/videos", &body)
	r.Header.Set("Content-Type", form.FormDataContentType())
	p, err := readInput(httptest.NewRecorder(), r)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.validateVideoRequest(); err != nil {
		t.Fatal(err)
	}
	if len(p.Medias) != 4 || !bytes.Equal(p.Reference, png) {
		t.Fatal("lost multipart media")
	}
	for i, m := range p.Medias {
		if m.Role != roles[i] || !bytes.Equal(m.Data, payloads[i]) {
			t.Fatal("changed order or bytes", i)
		}
	}
	encoded := base64.StdEncoding.EncodeToString(png)
	p, err = readNativeVideoFixture(t, `{"model":"new_video","medias":[{"role":"end_image","data":"`+encoded+`"},{"role":"end_image","data":"`+encoded+`"}]}`)
	if err != nil || len(p.Medias) != 2 {
		t.Fatal("deduplicated repeated references", p, err)
	}
}

func TestVideoRequestRejectsInvalidImageHeaders(t *testing.T) {
	badPNG := []byte("\x89PNG\r\n\x1a\n")
	for _, p := range []input{
		{Model: "new_video", Reference: badPNG},
		{Model: "new_video", Medias: []VideoMedia{{Role: "end_image", Data: badPNG}}},
	} {
		if err := p.validateVideoRequest(); err == nil {
			t.Fatal("accepted a truncated reference image")
		}
	}
}

func TestNativeVideoWorkerKeepsNumbersAndRejectsOverrides(t *testing.T) {
	eng := &simulatedHiggsfield{}
	handler := newWorkerHandler(eng, Account{ID: "worker"}, "test-secret", nil)
	call := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/internal/jobs", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer test-secret")
		r.Header.Set("X-Worker-ID", "worker")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	if w := call(`{"model":"new_video","params":{"seed":9007199254740993}}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if eng.requests[0].Params["seed"] != json.Number("9007199254740993") {
		t.Fatal("worker rounded seed", eng.requests[0])
	}
	for _, body := range []string{
		`{"model":"new_video","params":{"model":"other"}}`,
		`{"model":"new_video","params":{"use_unlim":false}}`,
		`{"model":"new_video","params":{"count":2}}`,
		`{"model":"new_video","params":{"seed":1,"seed":2}}`,
		`{"model":"new_video","draft_job_id":"video_local"}`,
	} {
		if w := call(body); w.Code != 400 {
			t.Fatal("worker accepted override", body, w.Code)
		}
	}
	if len(eng.requests) != 1 {
		t.Fatal("invalid payload reached engine")
	}
}

func TestNativeVideoMultiModalUploadAndParams(t *testing.T) {
	e, f := mcpFixture(t, "Plus", "object")
	png := []byte("\x89PNG\r\n\x1a\nreference")
	path := filepath.Join(t.TempDir(), "reference.png")
	if err := os.WriteFile(path, png, 0600); err != nil {
		t.Fatal(err)
	}
	refs := []VideoMedia{{Role: "end_image", Data: png}, {Role: "video_references", Data: nativeTestMP4("isom", 5)}, {Role: "audio_references", Data: []byte("ID3\x04\x00\x00\x00\x00\x00\x00audio")}}
	kinds := []string{"image", "image", "video", "audio"}
	for i := range kinds {
		f.answers["media_upload"] = append(f.answers["media_upload"], fmt.Sprintf(`{"media_id":"ref-%d","upload_url":"https://storage.googleapis.com/bucket/ref-%d"}`, i, i))
		f.answers["media_confirm"] = append(f.answers["media_confirm"], `{}`)
	}
	f.answers["generate_video"] = []string{`{"job_id":"native-job"}`}
	uploaded, confirmed := 0, 0
	e.uploadClient = func(context.Context) (*http.Client, error) {
		return &http.Client{Transport: assetTransport(func(r *http.Request) (*http.Response, error) {
			data, err := io.ReadAll(r.Body)
			if err != nil || len(data) == 0 || r.Method != "PUT" || r.Header.Get("Authorization") != "" {
				t.Fatal("bad upload", err)
			}
			uploaded++
			return &http.Response{StatusCode: 204, Body: http.NoBody, Header: make(http.Header)}, nil
		})}, nil
	}
	f.onCall = func(name string, args map[string]any) {
		if name == "media_confirm" {
			if args["type"] != kinds[confirmed] || uploaded != confirmed+1 {
				t.Fatal("wrong media confirmation", args)
			}
			confirmed++
		}
		if name == "generate_video" {
			p := args["params"].(map[string]any)
			if p["model"] != "future_video" || p["mode"] != "edit" || p["seed"] != json.Number("9007199254740993") || p["use_unlim"] != false || p["count"] != 1 {
				t.Fatal(p)
			}
			if p["duration"] != nil || p["resolution"] != nil || p["aspect_ratio"] != nil || p["generate_audio"] != nil {
				t.Fatal("injected defaults", p)
			}
			want := []map[string]string{{"role": "start_image", "value": "ref-0"}, {"role": "end_image", "value": "ref-1"}, {"role": "video_references", "value": "ref-2"}, {"role": "audio_references", "value": "ref-3"}}
			if !reflect.DeepEqual(p["medias"], want) {
				t.Fatalf("wrong media roles: %+v", p["medias"])
			}
		}
	}
	id, err := e.Create(t.Context(), Account{}, GenerateRequest{Model: "future_video", Params: map[string]any{"mode": "edit", "seed": json.Number("9007199254740993")}, ReferencePath: path, Medias: refs})
	if err != nil || id != "native-job" || uploaded != 4 || confirmed != 4 {
		t.Fatalf("id=%s uploads=%d confirmations=%d err=%v", id, uploaded, confirmed, err)
	}
}

func TestNativeVideoModesAndPresetDimensions(t *testing.T) {
	for _, tc := range []struct{ size, resolution, ratio string }{
		{"3840x2160", "4k", "16:9"}, {"1112x834", "720p", "4:3"}, {"960x960", "720p", "1:1"},
	} {
		d, err := videoDimensions(tc.size)
		if err != nil || d.resolution != tc.resolution || d.ratio != tc.ratio {
			t.Fatalf("%s: %+v %v", tc.size, d, err)
		}
	}
	for _, tc := range []struct {
		name              string
		params            map[string]any
		draft, resolution string
	}{
		{"edit", map[string]any{"mode": "video_edit", "duration": 12, "aspect_ratio": "1:1", "resolution": "1080p"}, "", "1080p"},
		{"draft", map[string]any{"draft": true}, "", "480p"},
		{"finalize", map[string]any{"duration": 12, "aspect_ratio": "1:1", "resolution": "1080p"}, "upstream-draft", "1080p"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, f := mcpFixture(t, "Plus", "object")
			f.answers["generate_video"] = []string{`{"job_id":"mode-job"}`}
			f.onCall = func(name string, args map[string]any) {
				if name != "generate_video" {
					return
				}
				p := args["params"].(map[string]any)
				if p["duration"] != nil || p["aspect_ratio"] != nil || p["resolution"] != tc.resolution {
					t.Fatal("ignored fields or defaults reached upstream", p)
				}
				if tc.draft != "" && p["draft_job_id"] != tc.draft {
					t.Fatal("lost resolved draft", p)
				}
			}
			_, err := e.Create(t.Context(), Account{}, GenerateRequest{Model: "seedance_2_5", Params: tc.params, DraftJobID: tc.draft})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestNativeVideoDefaultsOnlyApplyToLegacyShape(t *testing.T) {
	for _, body := range []string{
		`{"model":"seedance_2_5","mode":"omni_reference"}`,
		`{"model":"seedance_2_5","params":{"seed":42}}`,
		`{"model":"seedance_2_0","params":{"mode":"fast"}}`,
	} {
		p, err := readNativeVideoFixture(t, body)
		if err != nil {
			t.Fatal(err)
		}
		if err = p.validate(); err != nil || p.Seconds != "" || p.Size != "" {
			t.Fatalf("native defaults: %+v %v", p, err)
		}
	}
	png := []byte("\x89PNG\r\n\x1a\nreference")
	p := input{Model: "seedance_2_5", Medias: []VideoMedia{{Role: "start_image", Data: png}}}
	if err := p.validate(); err != nil || p.Seconds != "" || p.Size != "" {
		t.Fatalf("role defaults: %+v %v", p, err)
	}
	for _, draft := range []bool{false, true} {
		e, f := mcpFixture(t, "Plus", "object")
		f.answers["media_upload"] = []string{`{"media_id":"ref","upload_url":"https://storage.googleapis.com/bucket/ref"}`}
		f.answers["media_confirm"] = []string{`{}`}
		f.answers["generate_video"] = []string{`{"job_id":"native-job"}`}
		e.uploadClient = func(context.Context) (*http.Client, error) {
			return &http.Client{Transport: assetTransport(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
			})}, nil
		}
		f.onCall = func(name string, args map[string]any) {
			if name != "generate_video" {
				return
			}
			params := args["params"].(map[string]any)
			if params["mode"] != "omni_reference" || params["duration"] != nil || params["aspect_ratio"] != nil || params["generate_audio"] != nil {
				t.Fatal("native inference changed defaults", params)
			}
			if draft && params["resolution"] != "480p" {
				t.Fatal("draft did not use its required resolution", params)
			}
			if !draft && params["resolution"] != nil {
				t.Fatal("native media received a legacy resolution", params)
			}
		}
		params := map[string]any{}
		if draft {
			params["draft"] = true
		}
		if _, err := e.Create(t.Context(), Account{}, GenerateRequest{Model: p.Model, Medias: p.Medias, Params: params}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestNativeVideoModeSpecialCasesAreModelScoped(t *testing.T) {
	for _, model := range []string{"future_video", "seedance_2_0", "kling3_0_turbo"} {
		for _, mode := range []string{"video_edit", "video_extension"} {
			e, f := mcpFixture(t, "Plus", "object")
			f.answers["generate_video"] = []string{`{"job_id":"native-job"}`}
			f.onCall = func(name string, args map[string]any) {
				if name != "generate_video" {
					return
				}
				p := args["params"].(map[string]any)
				if p["duration"] != 12 || p["aspect_ratio"] != "1:1" || p["mode"] != mode || p["resolution"] != nil {
					t.Fatal("another model received Seedance 2.5 rewrites", model, p)
				}
			}
			params := map[string]any{"mode": mode, "duration": 12, "aspect_ratio": "1:1", "draft": true}
			if _, err := e.Create(t.Context(), Account{}, GenerateRequest{Model: model, Params: params}); err != nil {
				t.Fatal(err)
			}
		}
	}
}
