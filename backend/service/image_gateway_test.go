package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Run the public gateway, SQLite scheduler and native account worker via HTTP.
// Only the remote MCP and its asset storage are replaced.
type imageGatewayFixture struct {
	*videoSystem
	reference   []byte
	submissions atomic.Int32
	uploads     atomic.Int32
	params      chan map[string]any
	uploaded    chan []byte
	confirmed   chan string
}

func newImageGatewayFixture(t *testing.T, model ...string) *imageGatewayFixture {
	t.Helper()
	s := &imageGatewayFixture{videoSystem: newVideoSystem(t)}
	s.params = make(chan map[string]any, 16)
	s.uploaded = make(chan []byte, maxMediaCount)
	s.confirmed = make(chan string, maxMediaCount)
	expectedModel := "gpt_image_2"
	if len(model) != 0 {
		expectedModel = model[0]
	}
	s.server.Client().Timeout = 15 * time.Second
	s.g.projects[sha256.Sum256([]byte("owner-key"))] = project{ID: "owner", Accounts: []string{"a"}}
	asset := image.NewRGBA(image.Rect(0, 0, 6, 4))
	for y := 0; y < 4; y++ {
		for x := 0; x < 6; x++ {
			asset.Set(x, y, color.RGBA{R: uint8(40 * x), G: uint8(60 * y), B: 10, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, asset); err != nil {
		t.Fatal(err)
	}
	s.reference = buf.Bytes()
	a := Account{ID: "a", Home: t.TempDir()}
	e := newMCPEngine(a)
	if err := e.auth.save("credentials.json", mcpTokens{Access: "private-test-mcp-token"}); err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if bearer(r) != "private-test-mcp-token" {
			t.Error("missing MCP bearer")
			w.WriteHeader(401)
			return
		}
		var req struct {
			ID     uint64
			Method string
			Params struct {
				Name      string
				Arguments struct {
					Params   map[string]any
					JobID    string
					MediaIDs []string `json:"media_ids"`
					Type     string
				}
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		switch req.Method {
		case "initialize":
			testMCPInitialize(w, req.ID, "image-session")
		case "notifications/initialized":
			w.WriteHeader(202)
		case "tools/list":
			var items []mcpTool
			for _, name := range []string{"list_workspaces", "balance", "media_upload", "media_confirm", "generate_image", "job_status"} {
				items = append(items, mcpTool{Name: name, InputSchema: json.RawMessage(`{"type":"object"}`)})
			}
			testMCPEnvelope(w, req.ID, map[string]any{"tools": items})
		case "tools/call":
			var result any
			switch req.Params.Name {
			case "list_workspaces":
				result = map[string]any{"workspaces": []map[string]any{{"id": "ws", "is_selected": true}}}
			case "balance":
				result = map[string]any{"plan": "Plus", "credits": 30}
			case "media_upload":
				result = map[string]any{"uploads": []map[string]any{{"media_id": "ref", "upload_url": "https://storage.googleapis.com/fixture/ref", "content_type": "image/png"}}}
			case "media_confirm":
				if len(req.Params.Arguments.MediaIDs) != 1 || req.Params.Arguments.MediaIDs[0] != "ref" || s.uploads.Load() == 0 {
					t.Error("confirmation before reference upload")
				}
				s.confirmed <- req.Params.Arguments.Type
				result = map[string]any{"results": []map[string]any{{"media_id": "ref"}}}
			case "generate_image":
				id := s.submissions.Add(1)
				p := req.Params.Arguments.Params
				if p["model"] != expectedModel || p["use_unlim"] != false || p["count"] != float64(1) {
					t.Errorf("unexpected model/billing/count: %v", p)
				}
				s.params <- p
				if p["prompt"] == "edit the reference" {
					media, _ := p["medias"].([]any)
					if len(media) != 1 {
						t.Error("missing confirmed reference")
					} else if row, ok := media[0].(map[string]any); !ok || row["value"] != "ref" || row["role"] != "image" {
						t.Error("incorrect reference media")
					}
				}
				if p["prompt"] == "upstream rejection" {
					result = map[string]any{"error": "insufficient credits"}
					break
				}
				result = map[string]any{"job_id": fmt.Sprintf("up-img-%d", id)}
			case "job_status":
				id := req.Params.Arguments.JobID
				if !strings.HasPrefix(id, "up-img-") {
					t.Errorf("unexpected upstream ID %s", id)
				}
				result = map[string]any{"generation": map[string]any{"id": id, "status": "completed", "results": map[string]string{"rawUrl": "https://media.example/result.png"}}}
			default:
				t.Errorf("unexpected tool %s", req.Params.Name)
				w.WriteHeader(400)
				return
			}
			testMCPEnvelope(w, req.ID, map[string]any{"structuredContent": result, "content": []any{}})
		default:
			t.Errorf("unexpected method %s", req.Method)
			w.WriteHeader(400)
		}
	}))
	t.Cleanup(upstream.Close)
	e.rpc.(*mcpRPC).endpoint = upstream.URL
	e.uploadClient = func(context.Context) (*http.Client, error) {
		return &http.Client{Transport: assetTransport(func(r *http.Request) (*http.Response, error) {
			b, err := io.ReadAll(r.Body)
			if err != nil || r.Method != "PUT" || r.Header.Get("Authorization") != "" || r.URL.String() != "https://storage.googleapis.com/fixture/ref" {
				t.Error("invalid reference upload")
			}
			if info, err := mediaMetadata(b); err != nil || r.Header.Get("Content-Type") != info.MIME {
				t.Errorf("invalid uploaded bytes or MIME: %v", err)
			}
			s.uploaded <- b
			s.uploads.Add(1)
			return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
		})}, nil
	}
	s.g.media = &http.Client{Transport: mediaTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" || r.URL.String() != "https://media.example/result.png" || r.Header.Get("Authorization") != "" {
			t.Error("invalid asset request")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"image/png"}}, Body: io.NopCloser(bytes.NewReader(s.reference))}, nil
	})}
	worker := httptest.NewServer(newWorkerHandler(e, a, "image-worker-token", &workerAccounts{provider: e, auth: e.auth}))
	t.Cleanup(worker.Close)
	s.g.workers["a"] = remote{account: "a", token: "image-worker-token", address: worker.URL, client: workerClient()}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.g.poll(ctx) }()
	t.Cleanup(func() { stop(); <-done })
	return s
}

type imageFixtureResponse struct {
	Created int64
	Data    []struct {
		URL string
		B64 string `json:"b64_json"`
	}
}

func readImageFixtureResponse(t *testing.T, b []byte) imageFixtureResponse {
	t.Helper()
	var out imageFixtureResponse
	if err := json.Unmarshal(b, &out); err != nil || out.Created <= 0 || len(out.Data) != 1 {
		t.Fatalf("invalid Images envelope: %v", err)
	}
	return out
}

func assertImageDimensions(t *testing.T, b []byte, format string, width, height int) {
	t.Helper()
	cfg, got, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil || got != format || cfg.Width != width || cfg.Height != height {
		t.Fatalf("image = %s %dx%d err %v; want %s %dx%d", got, cfg.Width, cfg.Height, err, format, width, height)
	}
}

func TestImageGatewayGenerationAndSignedDownload(t *testing.T) {
	s := newImageGatewayFixture(t)
	headers := http.Header{"Content-Type": {"application/json"}, "Idempotency-Key": {"image-photo"}}
	post := func(data string, status int) recordedResponse {
		return s.request("POST", "/v1/images/generations", "owner-key", headers, strings.NewReader(data), status)
	}
	first := post(`{"prompt":"first photo","model":"gpt-image-2","size":"1536x1024"}`, 200)
	b64 := readImageFixtureResponse(t, first.body)
	bytesOut, err := base64.StdEncoding.DecodeString(b64.Data[0].B64)
	if err != nil || b64.Data[0].URL != "" {
		t.Fatal("missing default base64 response", err)
	}
	assertImageDimensions(t, bytesOut, "png", 1536, 1024)
	second := post(`{"prompt":"first photo","model":"gpt_image_2","size":"1536x1024","output_format":"jpeg","output_compression":72,"response_format":"url"}`, 200)
	out := readImageFixtureResponse(t, second.body)
	href := out.Data[0].URL
	if !strings.HasPrefix(href, s.server.URL+"/v1/images/") || out.Data[0].B64 != "" || first.header.Get("X-Request-ID") == "" || second.header.Get("X-Request-ID") != first.header.Get("X-Request-ID") || s.submissions.Load() != 1 {
		t.Fatal("replay did not reuse local generation")
	}
	u, err := url.Parse(href)
	if err != nil {
		t.Fatal(err)
	}
	get := func(method, address string, status int) ([]byte, http.Header) {
		t.Helper()
		req, err := http.NewRequest(method, address, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := s.server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if response.StatusCode != status {
			t.Fatalf("%s download: got %d want %d", method, response.StatusCode, status)
		}
		b, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		return b, response.Header
	}
	jpegBytes, h := get("GET", href, 200)
	if h.Get("Content-Type") != "image/jpeg" {
		t.Fatal("wrong download MIME")
	}
	assertImageDimensions(t, jpegBytes, "jpeg", 1536, 1024)
	if b, h := get("HEAD", href, 200); len(b) != 0 || h.Get("Content-Length") != fmt.Sprint(len(jpegBytes)) {
		t.Fatal("invalid signed HEAD response")
	}
	q := u.Query()
	q.Set("format", "png")
	u.RawQuery = q.Encode()
	get("GET", u.String(), 403)
	options := imageOutput{response: "url", format: "jpeg", compression: 72}
	jobID := first.header.Get("X-Request-ID")
	originalRequest := httptest.NewRequest("GET", s.server.URL, nil)
	expired := imageDownloadURL(originalRequest, "owner", jobID, options, time.Now().Add(-time.Minute).Unix(), sha256.Sum256([]byte("owner-key")), "")
	get("GET", expired, 403)
	otherProject := imageDownloadURL(originalRequest, "other", jobID, options, time.Now().Add(time.Minute).Unix(), sha256.Sum256([]byte("other-key")), "")
	get("GET", otherProject, 404)
	post(`{"model":"gpt_image_2","size":"1536x1024","prompt":"changed"}`, 409)
	if s.submissions.Load() != 1 {
		t.Fatal("duplicate submission after replay")
	}
}

func TestImageGatewayEditAndRejections(t *testing.T) {
	s := newImageGatewayFixture(t)
	postEdit := func(field string, count int, mask bool, status int) recordedResponse {
		t.Helper()
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		if err := w.WriteField("prompt", "edit the reference"); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < count; i++ {
			p, err := w.CreateFormFile(field, "ref.png")
			if err != nil {
				t.Fatal(err)
			}
			if _, err = p.Write(s.reference); err != nil {
				t.Fatal(err)
			}
		}
		if mask {
			if err := w.WriteField("mask", "unsupported"); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return s.request("POST", "/v1/images/edits", "owner-key", http.Header{"Content-Type": {w.FormDataContentType()}, "Idempotency-Key": {"single-edit"}}, &buf, status)
	}
	for _, field := range []string{"image", "image[]"} {
		result := readImageFixtureResponse(t, postEdit(field, 1, false, 200).body)
		b, err := base64.StdEncoding.DecodeString(result.Data[0].B64)
		if err != nil {
			t.Fatal(err)
		}
		assertImageDimensions(t, b, "png", 6, 4)
	}
	var truncated bytes.Buffer
	form := multipart.NewWriter(&truncated)
	_ = form.WriteField("prompt", "corrupt input")
	file, err := form.CreateFormFile("image", "reference.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = file.Write(s.reference[:len(s.reference)-12]); err != nil {
		t.Fatal(err)
	}
	if err = form.Close(); err != nil {
		t.Fatal(err)
	}
	rejected := s.request("POST", "/v1/images/edits", "owner-key", http.Header{"Content-Type": {form.FormDataContentType()}}, &truncated, 400)
	if !bytes.Contains(rejected.body, []byte("could not be decoded")) {
		t.Fatal("corrupt image was not rejected during validation")
	}
	postEdit("image", 0, false, 400)
	postEdit("image", 2, false, 409) // Different native multi-image input cannot reuse the single-image key.
	postEdit("image", 1, true, 400)
	if s.uploads.Load() != 1 || s.submissions.Load() != 1 {
		t.Fatal("unexpected duplicate image or upload")
	}
	for _, body := range []string{`{"prompt":"none","n":2}`, `{"prompt":"none","response_format":"other"}`, `{"prompt":"none","trial_only":true}`, `{"prompt":"none","stream":true}`} {
		reply := s.request("POST", "/v1/images/generations", "owner-key", http.Header{"Content-Type": {"application/json"}}, strings.NewReader(body), 400)
		if !bytes.Contains(reply.body, []byte(`"invalid_request_error"`)) {
			t.Fatal("missing structured error")
		}
	}
	s.request("POST", "/v1/images/generations", "bad-key", http.Header{"Content-Type": {"application/json"}}, strings.NewReader(`{"prompt":"none"}`), 401)
	for i := 0; i < 2; i++ {
		resp := s.request("POST", "/v1/images/generations", "owner-key", http.Header{"Content-Type": {"application/json"}, "Idempotency-Key": {"failed-editing-job"}}, strings.NewReader(`{"prompt":"upstream rejection"}`), 402)
		if resp.header.Get("x-should-retry") != "false" {
			t.Fatal("upstream billing rejection was marked retryable")
		}
	}
	if s.submissions.Load() != 2 {
		t.Fatal("unexpected submission count after rejected requests")
	}
}
