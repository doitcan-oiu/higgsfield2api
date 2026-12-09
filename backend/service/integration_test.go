package service

import (
	"bytes"
	"context"
	"crypto/sha256"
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
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type simulatedHiggsfield struct {
	mu       sync.Mutex
	requests []GenerateRequest
	image    []byte
	polled   []string
	failure  *UpstreamError
}

func (s *simulatedHiggsfield) Create(_ context.Context, _ Account, r GenerateRequest) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, r)
	if r.ReferencePath != "" {
		b, err := os.ReadFile(r.ReferencePath)
		if err != nil {
			return "", err
		}
		s.image = b
	}
	if s.failure != nil {
		return "", s.failure
	}
	return fmt.Sprintf("up-%d", len(s.requests)), nil
}

func (s *simulatedHiggsfield) Get(_ context.Context, a Account, id string) (JobState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.polled = append(s.polled, id)
	return JobState{Status: "completed", Progress: 100, ResultURL: "https://media.example/" + a.ID + "/" + id}, nil
}

func (s *simulatedHiggsfield) Balance(context.Context, Account) (json.RawMessage, error) {
	return json.RawMessage(`{"credits":100}`), nil
}

type mediaTransport func(*http.Request) (*http.Response, error)

func (f mediaTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type videoSystem struct {
	t       *testing.T
	g       gateway
	dbPath  string
	server  *httptest.Server
	engines map[string]*simulatedHiggsfield
}

func newVideoSystem(t *testing.T) *videoSystem {
	t.Helper()
	s := &videoSystem{t: t, dbPath: filepath.Join(t.TempDir(), "jobs.db"), engines: map[string]*simulatedHiggsfield{}}
	s.g.cfg = config{PerAccount: 1, Global: 2, PollSeconds: 1}
	s.g.workers = map[string]remote{}
	for _, id := range []string{"a", "b"} {
		eng := &simulatedHiggsfield{}
		s.engines[id] = eng
		token := "worker-secret-" + id
		worker := httptest.NewServer(newWorkerHandler(eng, Account{ID: id}, token, nil))
		t.Cleanup(worker.Close)
		s.g.workers[id] = remote{address: worker.URL, account: id, token: token, client: workerClient()}
	}
	s.g.projects = map[[32]byte]project{
		sha256.Sum256([]byte("owner-key")):      {ID: "owner", Accounts: []string{"a", "b"}},
		sha256.Sum256([]byte("other-key")):      {ID: "other", Accounts: []string{"b"}},
		sha256.Sum256([]byte("fresh-pool-key")): {ID: "fresh-pool", Accounts: []string{"a", "b"}},
	}
	s.start()
	t.Cleanup(func() { s.server.Close(); s.g.store.Close() })
	return s
}

func (s *videoSystem) start() {
	s.t.Helper()
	db, err := openStore(s.dbPath)
	if err != nil {
		s.t.Fatal(err)
	}
	if err := db.RecoverInterrupted(context.Background()); err != nil {
		s.t.Fatal(err)
	}
	s.g.store = db
	s.server = httptest.NewServer(s.g.handler())
}

type recordedResponse struct {
	header http.Header
	body   []byte
}

func (s *videoSystem) request(method, path, key string, headers http.Header, body io.Reader, wantCode int) recordedResponse {
	s.t.Helper()
	req, err := http.NewRequest(method, s.server.URL+path, body)
	if err != nil {
		s.t.Fatal(err)
	}
	for h, vs := range headers {
		for _, v := range vs {
			req.Header.Add(h, v)
		}
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := s.server.Client().Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != wantCode {
		s.t.Fatalf("%s %s: status %d, want %d, body %s, error %v", method, path, resp.StatusCode, wantCode, b, err)
	}
	return recordedResponse{resp.Header, b}
}

func (s *videoSystem) postJSON(key, idem, body string, code int) recordedResponse {
	s.t.Helper()
	return s.request("POST", "/v1/videos", key, http.Header{"Content-Type": {"application/json"}, "Idempotency-Key": {idem}}, strings.NewReader(body), code)
}

func TestRetiredVideoModelAndHistoricalReplay(t *testing.T) {
	s := newVideoSystem(t)
	ctx := context.Background()
	// This digest came from the pre-retirement representation with default
	// seconds and size. Keep the fixture independent of today's serializer.
	const digest = "1bca69289e76d0bd9f6c144967b8b0ceee2c5c83e8dc6921989655036382820d"
	j, _, err := s.g.store.Reserve(ctx, Job{ID: "video_legacy", OwnerID: "owner", Kind: "video", Model: "seedance1_5", Seconds: "4", Size: "1280x720"}, "old-key", digest, []string{"a"}, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	legacyPath := "/v1/videos/" + j.ID
	s.request("GET", legacyPath, "owner-key", nil, nil, 200)
	for _, body := range []string{`{"prompt":"harbour","model":"seedance1_5"}`, `{"prompt":"harbour"}`} {
		if replay := s.postJSON("owner-key", "old-key", body, 200); replay.header.Get("Location") != legacyPath {
			t.Fatal("did not replay the original job")
		}
	}
	s.postJSON("owner-key", "old-key", `{"prompt":"different"}`, 409)
	s.postJSON("other-key", "old-key", `{"prompt":"harbour","model":"seedance1_5"}`, 400)
	rejected := s.postJSON("owner-key", "new-key", `{"prompt":"harbour","model":"seedance1_5"}`, 400)
	if !bytes.Contains(rejected.body, []byte("seedance_2_5")) || !bytes.Contains(rejected.body, []byte("已停用")) {
		t.Fatal("missing actionable retirement error")
	}
	models := s.request("GET", "/v1/models", "owner-key", nil, nil, 200)
	if bytes.Contains(models.body, []byte("seedance1_5")) || !bytes.Contains(models.body, []byte("seedance_2_5")) {
		t.Fatal("wrong published video model catalog")
	}
	for _, e := range s.engines {
		e.mu.Lock()
		generations := len(e.requests)
		e.mu.Unlock()
		if generations != 0 {
			t.Fatal("replay or retired-model request spent another generation")
		}
	}
}

func TestVideoAPIWorkersPersistenceAndDownload(t *testing.T) {
	s := newVideoSystem(t)
	const body = `{"model":"seedance_2_5","prompt":"hello","seconds":8}`
	first := s.postJSON("owner-key", "first", body, 200)
	firstPath := first.header.Get("Location")
	if bytes.Contains(first.body, []byte(`"usage"`)) {
		t.Fatalf("queued job included final usage: %s", first.body)
	}
	if !strings.HasPrefix(firstPath, "/v1/videos/video_") || !bytes.Contains(first.body, []byte(`"seconds":"8"`)) {
		t.Fatalf("invalid video response: %s %s", firstPath, first.body)
	}
	var form bytes.Buffer
	w := multipart.NewWriter(&form)
	if err := w.WriteField("prompt", "hello"); err != nil {
		t.Fatal(err)
	}
	part, err := w.CreateFormFile("input_reference", "first.png")
	if err != nil {
		t.Fatal(err)
	}
	var img bytes.Buffer
	if err := png.Encode(&img, image.NewGray(image.Rect(0, 0, 1280, 960))); err != nil {
		t.Fatal(err)
	}
	ref := img.Bytes()
	if _, err := part.Write(ref); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	second := s.request("POST", "/v1/videos", "owner-key", http.Header{"Content-Type": {w.FormDataContentType()}}, &form, 200)
	secondPath := second.header.Get("Location")
	if secondPath == "" || secondPath == firstPath || !bytes.Equal(s.engines["b"].image, ref) {
		t.Fatalf("second job did not reach worker b with its image: %s", second.body)
	}
	if _, err := os.Stat(s.engines["b"].requests[0].ReferencePath); !os.IsNotExist(err) {
		t.Fatal("worker did not clean up temporary reference")
	}
	if replay := s.postJSON("owner-key", "first", body, 200); replay.header.Get("Location") != firstPath {
		t.Fatal("idempotent retry returned another job")
	}
	s.postJSON("owner-key", "first", `{"prompt":"changed"}`, 409)
	full := s.postJSON("owner-key", "third", body, 429)
	if full.header.Get("Retry-After") == "" {
		t.Fatal("capacity response missing Retry-After")
	}
	s.request("GET", firstPath+"/content", "owner-key", nil, nil, 409)
	s.request("GET", firstPath, "wrong-key", nil, nil, 401)
	s.request("GET", firstPath, "other-key", nil, nil, 404)
	s.request("GET", firstPath+"/content", "other-key", nil, nil, 404)

	// A fresh gateway instance takes over the SQLite database before either
	// job has been polled. Both accounts intentionally return the same job ID.
	s.server.Close()
	if err := s.g.store.Close(); err != nil {
		t.Fatal(err)
	}
	s.start()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.g.poll(ctx) }()
	defer func() { cancel(); <-done }()
	// Both requests used "hello". The second also uploaded an image.
	for _, path := range []string{firstPath, secondPath} {
		deadline := time.Now().Add(5 * time.Second)
		for {
			result := s.request("GET", path, "owner-key", nil, nil, 200)
			if bytes.Contains(result.body, []byte(`"status":"completed"`)) {
				var video struct {
					Usage       map[string]int64
					UsageSource string `json:"usage_source"`
				}
				if err := json.Unmarshal(result.body, &video); err != nil || video.UsageSource != "local_tokenizer" || len(video.Usage) != 1 || video.Usage["prompt_tokens"] != 1 {
					t.Fatalf("unexpected completed video usage: %s", result.body)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("job did not finish: %s", result.body)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	for id, e := range s.engines {
		e.mu.Lock()
		ok := len(e.requests) == 1 && slices.Equal(e.polled, []string{"up-1"})
		e.mu.Unlock()
		if !ok {
			t.Fatalf("unexpected resubmission or polling on account %s", id)
		}
	}
	const clip = "\x00\x00\x00\x18ftypmp42"
	s.g.media = mediaClient()
	s.g.media.Transport = mediaTransport(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("Authorization") != "" || req.Header.Get("Cookie") != "" || req.Header.Get("User-Agent") != "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36" {
			return nil, fmt.Errorf("unexpected CDN request headers")
		}
		if req.URL.Path == "/a/up-1" {
			resp := httptest.NewRecorder()
			resp.Header().Set("Location", "https://cdn.example/asset/up-1")
			resp.Header().Set("Set-Cookie", "upstream-session=private-fixture")
			resp.WriteHeader(http.StatusFound)
			return resp.Result(), nil
		}
		if req.URL.String() != "https://cdn.example/asset/up-1" {
			return nil, fmt.Errorf("unexpected CDN request to %s", req.URL.Path)
		}
		resp := httptest.NewRecorder()
		resp.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(resp, req, "output.mp4", time.Time{}, strings.NewReader(clip))
		return resp.Result(), nil
	})
	if got := s.request("GET", firstPath+"/content", "owner-key", http.Header{"Cookie": {"gateway-session=private-fixture"}}, nil, 200); string(got.body) != clip || got.header.Get("Content-Type") != "video/mp4" {
		t.Fatalf("incorrect media download: %q", got.body)
	}
	if got := s.request("HEAD", firstPath+"/content", "owner-key", nil, nil, 200); len(got.body) != 0 || got.header.Get("Content-Length") != fmt.Sprint(len(clip)) {
		t.Fatalf("incorrect HEAD response: %v %q", got.header, got.body)
	}
	if got := s.request("GET", firstPath+"/content", "owner-key", http.Header{"Range": {"bytes=4-7"}}, nil, 206); string(got.body) != "ftyp" {
		t.Fatalf("incorrect range response: %q", got.body)
	}
	// The same idempotency key in another project belongs to that project.
	other := s.postJSON("other-key", "first", body, 200)
	otherPath := other.header.Get("Location")
	if otherPath == firstPath {
		t.Fatal("idempotency key leaked another project's job")
	}
	s.request("GET", otherPath, "owner-key", nil, nil, 404)
}

func TestVideoAPIUpstreamFailureNeverResubmits(t *testing.T) {
	for _, failure := range []UpstreamError{
		{Status: 429, Message: "Higgsfield rate-limited this account."},
		{Status: 502, Message: "Could not reach Higgsfield MCP.", Uncertain: true},
	} {
		t.Run(fmt.Sprint(failure.Status), func(t *testing.T) {
			s := newVideoSystem(t)
			s.engines["a"].failure = &failure
			const body = `{"prompt":"a river"}`
			submitStatus := failure.Status
			if failure.Uncertain {
				submitStatus = 200
			}
			create := s.postJSON("owner-key", "repeat", body, submitStatus)
			location := create.header.Get("Location")
			if failure.Uncertain {
				// This is the wording persisted by older gateway versions.
				_, err := s.g.store.db.Exec("UPDATE jobs SET error=? WHERE id=?", "Submission outcome unknown after restart. Check Higgsfield Assets before creating another job.", strings.TrimPrefix(location, "/v1/videos/"))
				if err != nil {
					t.Fatal(err)
				}
			}
			replay := s.postJSON("owner-key", "repeat", body, 200)
			status := s.request("GET", location, "owner-key", nil, nil, 200)
			for _, got := range []recordedResponse{create, replay, status} {
				if strings.Contains(strings.ToLower(string(got.body)), "higgsfield") || (failure.Uncertain && !bytes.Contains(got.body, []byte("submission_unknown"))) {
					t.Fatalf("unexpected public failure: %s", got.body)
				}
			}
			if failure.Status == 429 {
				// A new project whose rotation starts with a must honor a's
				// cooldown rather than advance to b before the deadline.
				limited := s.postJSON("fresh-pool-key", "new", body, 429)
				if limited.header.Get("Retry-After") == "" || !bytes.Contains(limited.body, []byte("upstream_rate_limited")) {
					t.Fatalf("missing account cooldown response: %s", limited.body)
				}
			}
			if replay.header.Get("Location") != create.header.Get("Location") || !bytes.Contains(replay.body, []byte(`"status":"failed"`)) {
				t.Fatalf("incorrect retry after failed submission: %s", replay.body)
			}
			if len(s.engines["a"].requests) != 1 || len(s.engines["b"].requests) != 0 {
				t.Fatal("failed generation was submitted again")
			}
		})
	}
}
