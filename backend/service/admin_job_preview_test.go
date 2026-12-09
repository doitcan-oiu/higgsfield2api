package service

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAdminPreviewSessionThumbnailsAndStorage(t *testing.T) {
	ctx := context.Background()
	s, err := openStore(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	imageJob := completedMediaJob(t, s, "image", "img_preview")
	videoJob := completedMediaJob(t, s, "video", "video_preview")
	if _, _, err := s.Reserve(ctx, Job{ID: "img_waiting", OwnerID: "demo", Kind: "image"}, "", "test", []string{"account"}, 3, 4); err != nil {
		t.Fatal(err)
	}
	// Turning proxy on after completion would archive these originals on a
	// public content request; the private preview must leave them untouched.
	if _, err := s.db.Exec("UPDATE media_settings SET proxy_images=1,proxy_videos=1"); err != nil {
		t.Fatal(err)
	}
	var pngFile bytes.Buffer
	if err := png.Encode(&pngFile, image.NewRGBA(image.Rect(0, 0, 480, 240))); err != nil {
		t.Fatal(err)
	}
	mp4 := []byte("\x00\x00\x00\x18ftypisom\x00\x00\x00\x00isomiso2fixture")
	var imageRequests atomic.Int32
	g := gateway{store: s, media: &http.Client{Transport: mediaTransport(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
			t.Fatal("admin credentials reached source")
		}
		blob, typ := mp4, "video/mp4"
		if strings.HasSuffix(r.URL.Path, imageJob.ID) {
			imageRequests.Add(1)
			blob, typ = pngFile.Bytes(), "image/png"
		}
		if strings.HasSuffix(r.URL.Path, "img_invalid") {
			blob, typ = []byte("<html>private-upstream-debug</html>"), "image/png"
		}
		resp, start := mediaResponse(typ, r.Header.Get("Range"), int64(len(blob)), time.Time{}, "")
		if r.Method == "GET" && resp.StatusCode != 416 {
			resp.Body = io.NopCloser(bytes.NewReader(blob[start : start+resp.ContentLength]))
		}
		resp.Header.Set("Location", "https://provider.invalid/?signed=private")
		resp.Header.Set("Set-Cookie", "private-source-cookie")
		resp.Header.Set("ETag", "private-source-etag")
		return resp, nil
	})}}
	key := "private-preview-admin-fixture-key-for-test"
	handler, manager, err := buildConsole(&g, key, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	var cookie *http.Cookie
	call := func(method, path, window string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "http://console.local/admin/api/"+path, nil)
		if cookie != nil {
			r.AddCookie(cookie)
		}
		if window != "" {
			r.Header.Set("Range", window)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s got %d, want %d, body length %d", method, path, w.Code, want, w.Body.Len())
		}
		if w.Header().Get("Location") != "" || w.Header().Get("Set-Cookie") != "" || w.Header().Get("ETag") != "" || strings.Contains(w.Body.String(), "private-upstream-debug") {
			t.Fatal("source leaked")
		}
		return w
	}
	call("GET", "jobs/"+imageJob.ID+"/preview?thumbnail=1", "", 401)
	req := httptest.NewRequest("POST", "http://console.local/admin/api/session", strings.NewReader(`{"key":"`+key+`"}`))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatal("fixture login failed")
	}
	cookie = w.Result().Cookies()[0]
	thumbURL := "jobs/" + imageJob.ID + "/preview?thumbnail=1"
	w = call("GET", thumbURL, "", 200)
	cfg, err := png.DecodeConfig(w.Body)
	if err != nil || cfg.Width != 160 || cfg.Height != 80 || !strings.Contains(w.Header().Get("Cache-Control"), "private") {
		t.Fatal("wrong thumbnail")
	}
	if w := call("HEAD", thumbURL, "", 200); w.Body.Len() != 0 || w.Header().Get("Content-Length") == "" || imageRequests.Load() != 1 {
		t.Fatal("thumbnail cache/HEAD failed")
	}
	w = call("GET", "jobs/"+imageJob.ID+"/preview?download=1", "", 200)
	if !bytes.Equal(w.Body.Bytes(), pngFile.Bytes()) || !strings.Contains(w.Header().Get("Content-Disposition"), imageJob.ID+".png") {
		t.Fatal("wrong image download")
	}
	videoURL := "jobs/" + videoJob.ID + "/preview"
	if w := call("GET", videoURL+"?download=1", "bytes=4-7", 206); w.Body.String() != "ftyp" || w.Header().Get("Content-Type") != "video/mp4" || !strings.Contains(w.Header().Get("Content-Disposition"), ".mp4") {
		t.Fatal("bad video seek or filename")
	}
	if w := call("HEAD", videoURL, "", 200); w.Body.Len() != 0 || w.Header().Get("Content-Length") != strconv.Itoa(len(mp4)) {
		t.Fatal("bad video HEAD")
	}
	if w := call("GET", videoURL, "bytes=999-1000", 416); w.Body.Len() != 0 || !strings.HasPrefix(w.Header().Get("Content-Range"), "bytes */") {
		t.Fatal("bad 416")
	}
	call("GET", videoURL+"?thumbnail=1", "", 400)
	call("GET", "jobs/img_waiting/preview", "", 409)
	call("GET", "jobs/missing/preview", "", 404)
	for _, j := range []Job{imageJob, videoJob} {
		if _, err := s.readArchive(ctx, j.ID); !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("preview enqueued an archive")
		}
	}
	// While a real copy is queued or retrying, preview can still read the source.
	bad := completedMediaJob(t, s, "image", "img_invalid")
	call("GET", "jobs/"+bad.ID+"/preview", "", 502)
	a, err := s.mediaForJob(ctx, videoJob, true)
	if err != nil || a.Status != "pending" {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE media_archives SET failures=2 WHERE job_id=?", videoJob.ID); err != nil {
		t.Fatal(err)
	}
	if w := call("GET", videoURL, "", 200); !bytes.Equal(w.Body.Bytes(), mp4) {
		t.Fatal("retrying preview failed")
	}
	// Complete an archive, remove the source and verify offline viewing.
	if _, err := s.db.Exec("UPDATE media_archives SET due_at=9999999999 WHERE job_id<>?", videoJob.ID); err != nil {
		t.Fatal(err)
	}
	lease, err := s.claimMedia(ctx)
	if err != nil {
		t.Fatal(err)
	}
	g.copyLeasedMedia(ctx, lease)
	g.media = &http.Client{Transport: mediaTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("ready preview contacted provider")
		return nil, nil
	})}
	if w := call("GET", videoURL, "", 200); !bytes.Equal(w.Body.Bytes(), mp4) {
		t.Fatal("offline archive preview failed")
	}
}
