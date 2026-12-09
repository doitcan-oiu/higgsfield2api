package service

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testEXRZIP(t *testing.T) []byte {
	t.Helper()
	var data bytes.Buffer
	z := zip.NewWriter(&data)
	f, err := z.Create("frames/000001.exr")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte{0x76, 0x2f, 0x31, 0x01, 2, 0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

func nativeStatusWorker(t *testing.T, answer string) remote {
	t.Helper()
	e, fixture := mcpFixture(t, "Plus", "object")
	fixture.answers["job_status"] = []string{answer}
	handler := newWorkerHandler(e, Account{ID: "account"}, "worker-secret", nil)
	return remote{address: "http://worker.test", token: "worker-secret", account: "account", client: &http.Client{Transport: mediaTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Result(), nil
	})}}
}

func TestNativeVideoStatusPreservesFinalEXRArtifact(t *testing.T) {
	for _, tc := range []struct {
		name, result, url, mime string
	}{
		{"EXR instead of raw input", `{"rawUrl":"https://media.example/input.mp4","exrUrl":"https://media.example/render.zip?grant=private"}`, "https://media.example/render.zip?grant=private", "application/zip"},
		{"EXR without raw", `{"exr_url":"https://media.example/render"}`, "https://media.example/render", "application/zip"},
		{"ProRes MOV", `{"rawUrl":"https://media.example/render.MOV?grant=private"}`, "https://media.example/render.MOV?grant=private", "video/quicktime"},
		{"WebM", `{"rawUrl":"https://media.example/render.webm"}`, "https://media.example/render.webm", "video/webm"},
		{"opaque MOV", `{"rawUrl":"https://media.example/render","mimeType":"video/quicktime"}`, "https://media.example/render", "video/quicktime"},
		{"ZIP URL is not provenance", `{"rawUrl":"https://media.example/arbitrary.zip","mimeType":"application/zip"}`, "https://media.example/arbitrary.zip", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Exercise private worker serialization too; client output_format
			// and a CDN suffix cannot introduce ZIP authorization.
			worker := nativeStatusWorker(t, `{"generation":{"id":"up-1","status":"completed","results":`+tc.result+`}}`)
			state, err := worker.status(t.Context(), "up-1")
			if err != nil || state.Status != "completed" || state.ResultURL != tc.url || state.MIMEType != tc.mime {
				t.Fatalf("status=%+v, error=%v", state, err)
			}
		})
	}
	for _, answer := range []string{
		`{"generation":{"id":"other-job","status":"completed","results":{"exrUrl":"https://media.example/frame.zip"}}}`,
		`{"generation":{"id":"up-1","status":"completed","results":{"exrUrl":"http://media.example/frame.zip"}}}`,
	} {
		worker := nativeStatusWorker(t, answer)
		if state, err := worker.status(t.Context(), "up-1"); err == nil || state.ResultURL != "" {
			t.Fatal("invalid EXR result was accepted", state, err)
		}
	}
}

func TestVideoArtifactMIMEPersistsAndDoesNotRevertToInput(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy.db")
	s, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	j := completedMediaJob(t, s, "video", "video_exr")
	if _, err := s.db.Exec("ALTER TABLE jobs DROP COLUMN mime_type"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	j, err = s.Get(ctx, j.OwnerID, j.ID)
	if err != nil || j.MIMEType != "" {
		t.Fatal("old job did not migrate", j, err)
	}
	exr := JobState{Status: "completed", ResultURL: "https://media.example/frames?grant=first", MIMEType: "application/zip"}
	if err := s.Update(ctx, j.OwnerID, j.ID, exr); err != nil {
		t.Fatal(err)
	}
	// A later status reply missing exrUrl must not replace the final frame
	// sequence with rawUrl, which can still be the unprocessed input video.
	if err := s.Update(ctx, j.OwnerID, j.ID, JobState{Status: "completed", ResultURL: "https://media.example/input.mp4", MIMEType: "video/mp4"}); err != nil {
		t.Fatal(err)
	}
	j, err = s.Get(ctx, j.OwnerID, j.ID)
	if err != nil || j.ResultURL != exr.ResultURL || j.MIMEType != exr.MIMEType {
		t.Fatal("EXR was replaced with input", j, err)
	}
	exr.ResultURL = "https://media.example/frames?grant=refreshed"
	if err := s.Update(ctx, j.OwnerID, j.ID, exr); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	j, err = s.Get(ctx, j.OwnerID, j.ID)
	if err != nil || j.ResultURL != exr.ResultURL || j.MIMEType != exr.MIMEType {
		t.Fatal("restart lost EXR provenance or refreshed URL", j, err)
	}
	image := completedMediaJob(t, s, "image", "img_unaffected")
	if err := s.Update(ctx, image.OwnerID, image.ID, exr); err != nil {
		t.Fatal(err)
	}
	image, err = s.Get(ctx, image.OwnerID, image.ID)
	if err != nil || image.MIMEType != "" {
		t.Fatal("video MIME changed image state", image, err)
	}
}

func TestNativeVideoArtifactDownloadsArchivesAndAdminDownloads(t *testing.T) {
	for _, tc := range []struct {
		name, mime, hint, suffix string
		data                     []byte
	}{
		{"mp4", "video/mp4", "", ".mp4", nativeTestMP4("isom", 3)},
		{"mov", "video/quicktime", "", ".mov", nativeTestMP4("qt  ", 3)},
		{"old mov", "video/quicktime", "", ".mov", []byte("\x00\x00\x00\x08wide\x00\x00\x00\x10mdat12345678")},
		{"webm", "video/webm", "", ".webm", testWebM(3000, nil, false, true)},
		{"exr", "application/zip", "application/zip", ".exr.zip", testEXRZIP(t)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := openStore(filepath.Join(t.TempDir(), "jobs.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			j := completedMediaJob(t, s, "video", "video_native")
			if tc.hint != "" {
				if err := s.Update(t.Context(), j.OwnerID, j.ID, JobState{Status: "completed", ResultURL: j.ResultURL, MIMEType: tc.hint}); err != nil {
					t.Fatal(err)
				}
				j.MIMEType = tc.hint
			}
			g := gateway{store: s, media: &http.Client{Transport: mediaTransport(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
					t.Fatal("gateway credentials reached asset download")
				}
				resp, start := mediaResponse("application/octet-stream", r.Header.Get("Range"), int64(len(tc.data)), time.Time{}, "")
				if r.Method == http.MethodGet && resp.StatusCode != 416 {
					resp.Body = io.NopCloser(bytes.NewReader(tc.data[start : start+resp.ContentLength]))
				}
				return resp, nil
			})}}
			// HEAD first also exercises a bounded container probe for older
			// opaque URLs without saved MIME metadata.
			for _, method := range []string{http.MethodHead, http.MethodGet} {
				r := httptest.NewRequest(method, "/v1/videos/"+j.ID+"/content", nil)
				r.SetPathValue("id", j.ID)
				w := httptest.NewRecorder()
				g.content(w, r, project{ID: j.OwnerID})
				if w.Code != 200 || w.Header().Get("Content-Type") != tc.mime || (method == http.MethodGet && !bytes.Equal(w.Body.Bytes(), tc.data)) || (method == http.MethodHead && w.Body.Len() != 0) {
					t.Fatalf("%s returned status %d MIME %s", method, w.Code, w.Header().Get("Content-Type"))
				}
				if tc.mime == "application/zip" && !strings.Contains(w.Header().Get("Content-Disposition"), ".exr.zip") {
					t.Fatal("EXR was not an attachment")
				}
			}
			j, err = s.Get(t.Context(), j.OwnerID, j.ID)
			if err != nil || j.MIMEType != tc.mime {
				t.Fatal("observed MIME was not saved", j, err)
			}
			public := httptest.NewRecorder()
			g.writeVideo(public, httptest.NewRequest(http.MethodGet, "/v1/videos/"+j.ID, nil), j)
			var result struct {
				MIMEType string `json:"mime_type"`
			}
			if public.Code != 200 || json.Unmarshal(public.Body.Bytes(), &result) != nil || result.MIMEType != tc.mime || bytes.Contains(public.Body.Bytes(), []byte("provider.invalid")) {
				t.Fatal("public task lost MIME or exposed the upstream URL", public.Body.String())
			}
			preview := httptest.NewRecorder()
			g.previewJob(preview, httptest.NewRequest("GET", "/preview?download=1", nil), j, nil)
			if preview.Code != 200 || preview.Header().Get("Content-Type") != tc.mime || !strings.Contains(preview.Header().Get("Content-Disposition"), tc.suffix) || !bytes.Equal(preview.Body.Bytes(), tc.data) {
				t.Fatalf("admin download lost format: %d %v", preview.Code, preview.Header())
			}
			profile := mediaStorageProfile{Backend: "local"}
			key, typ, n, _, err := g.copyMedia(t.Context(), j, profile)
			if err != nil || typ != tc.mime || !strings.HasSuffix(key, tc.suffix) || n != int64(len(tc.data)) {
				t.Fatalf("archive: key=%s MIME=%s size=%d error=%v", key, typ, n, err)
			}
			stored, err := openMedia(t.Context(), profile, s.mediaRoot, key, http.MethodGet, "bytes=4-7")
			if err != nil {
				t.Fatal(err)
			}
			defer stored.Body.Close()
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodGet, "/v1/media/video_native/content", nil)
			r.SetPathValue("id", j.ID)
			serveMediaResponse(w, r, stored, typ)
			if w.Code != 206 || w.Header().Get("Content-Type") != tc.mime || !bytes.Equal(w.Body.Bytes(), tc.data[4:8]) {
				t.Fatal("stored range lost MIME or bytes", w.Code, w.Header())
			}
			if tc.mime == "application/zip" && !strings.HasPrefix(w.Header().Get("Content-Disposition"), "attachment;") {
				t.Fatal("stored EXR range was not an attachment")
			}
		})
	}
}

func TestVideoZIPRequiresExplicitEXRProvenanceAndBytes(t *testing.T) {
	for _, tc := range []struct {
		name, hint string
		data       []byte
	}{
		{"arbitrary ZIP", "", testEXRZIP(t)},
		{"ZIP disguised as MP4", "video/mp4", testEXRZIP(t)},
		{"EXR URL returning raw video", "application/zip", nativeTestMP4("isom", 5)},
		{"EXR URL returning HTML", "application/zip", []byte("<html>not a ZIP</html>")},
		{"audio container", "", nativeTestMP4("M4A ", 5)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := openStore(filepath.Join(t.TempDir(), "jobs.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			j := completedMediaJob(t, s, "video", "video_rejected")
			if err := s.Update(t.Context(), j.OwnerID, j.ID, JobState{Status: "completed", ResultURL: j.ResultURL, MIMEType: tc.hint}); err != nil {
				t.Fatal(err)
			}
			j.MIMEType = tc.hint
			g := gateway{store: s, media: &http.Client{Transport: mediaTransport(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, ContentLength: int64(len(tc.data)), Header: http.Header{"Content-Type": {"video/mp4"}}, Body: io.NopCloser(bytes.NewReader(tc.data))}, nil
			})}}
			r := httptest.NewRequest(http.MethodGet, "/v1/videos/"+j.ID+"/content", nil)
			r.SetPathValue("id", j.ID)
			w := httptest.NewRecorder()
			g.content(w, r, project{ID: j.OwnerID})
			if w.Code != 502 || bytes.Equal(w.Body.Bytes(), tc.data) {
				t.Fatal("invalid artifact reached public download", w.Code)
			}
			if key, _, _, _, err := g.copyMedia(t.Context(), j, mediaStorageProfile{Backend: "local"}); err == nil || key != "" {
				t.Fatal("invalid artifact reached storage", key, err)
			}
		})
	}
	for _, key := range []string{"video/arbitrary.zip", "image/arbitrary.exr.zip", "arbitrary.exr.zip"} {
		if typ, err := mediaKeyType(key); err == nil || typ != "" {
			t.Fatal("arbitrary ZIP storage key accepted", key, typ, err)
		}
	}
}

func TestExpiredVideoURLRefreshKeepsEXRProvenance(t *testing.T) {
	s, err := openStore(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	j := completedMediaJob(t, s, "video", "video_expired")
	worker := nativeStatusWorker(t, `{"generation":{"id":"up-video_expired","status":"completed","results":{"rawUrl":"https://media.example/input.mp4","exrUrl":"https://media.example/final.zip"}}}`)
	data := testEXRZIP(t)
	g := gateway{store: s, workers: map[string]remote{"account": worker}, media: &http.Client{Transport: mediaTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "provider.invalid" {
			return &http.Response{StatusCode: 403, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("expired"))}, nil
		}
		if r.URL.String() != "https://media.example/final.zip" {
			t.Fatalf("download selected raw input: %s", r.URL)
		}
		return &http.Response{StatusCode: 200, ContentLength: int64(len(data)), Header: http.Header{"Content-Type": {"application/zip"}}, Body: io.NopCloser(bytes.NewReader(data))}, nil
	})}}
	r := httptest.NewRequest(http.MethodGet, "/v1/videos/"+j.ID+"/content", nil)
	r.SetPathValue("id", j.ID)
	w := httptest.NewRecorder()
	g.content(w, r, project{ID: j.OwnerID})
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/zip" || !bytes.Equal(w.Body.Bytes(), data) {
		t.Fatal("refresh lost EXR provenance", w.Code, w.Header(), w.Body.String())
	}
}
