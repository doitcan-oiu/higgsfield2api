package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func completedMediaJob(t *testing.T, s *Store, kind, id string) Job {
	t.Helper()
	ctx := context.Background()
	j, _, err := s.Reserve(ctx, Job{ID: id, OwnerID: "demo", Kind: kind, Size: "auto", Model: "test-model"}, "", "test", []string{"account"}, 3, 4)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Submitted(ctx, "demo", id, "up-"+id); err != nil {
		t.Fatal(err)
	}
	if err := s.Update(ctx, "demo", id, JobState{Status: "completed", ResultURL: "https://provider.invalid/signed/" + id + "?secret=private"}); err != nil {
		t.Fatal(err)
	}
	j, err = s.Get(ctx, j.OwnerID, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func TestMediaArchiveRestartShareAndOfflineDelivery(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "jobs.db")
	s, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("UPDATE media_settings SET proxy_videos=1,proxy_images=1,public_base_url='https://files.example.test'"); err != nil {
		t.Fatal(err)
	}
	v := completedMediaJob(t, s, "video", "video_demo")
	i := completedMediaJob(t, s, "image", "img_demo")
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	// The destination was snapshotted before a restart or settings change.
	s, err = openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.db.Exec("UPDATE media_settings SET proxy_videos=0,proxy_images=0"); err != nil {
		t.Fatal(err)
	}
	mp4 := []byte("\x00\x00\x00\x18ftypisom\x00\x00\x00\x00isomiso2mock-media")
	var pic bytes.Buffer
	if err = png.Encode(&pic, image.NewRGBA(image.Rect(0, 0, 2, 3))); err != nil {
		t.Fatal(err)
	}
	var downloads atomic.Int32
	g := gateway{store: s, projects: map[[32]byte]project{sha256.Sum256([]byte("app-key")): {ID: "demo"}}}
	g.media = &http.Client{Transport: mediaTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "provider.invalid" || r.Method != "GET" || r.Header.Get("Authorization") != "" {
			t.Error("wrong source request")
		}
		downloads.Add(1)
		data := mp4
		if strings.HasSuffix(r.URL.Path, i.ID) {
			data = pic.Bytes()
		}
		return &http.Response{StatusCode: 200, ContentLength: int64(len(data)), Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(data))}, nil
	})}
	pending := httptest.NewRecorder()
	g.writeVideo(pending, httptest.NewRequest("GET", "/v1/videos/"+v.ID, nil), v)
	var rep struct {
		Status, URL string
		MediaStatus string `json:"media_status"`
	}
	if pending.Code != 200 || json.Unmarshal(pending.Body.Bytes(), &rep) != nil || rep.Status != "in_progress" || rep.MediaStatus != "pending" || rep.URL != "" {
		t.Fatal("video finished polling before its archived file was available")
	}
	workers, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { g.archiveWorker(workers, false); close(done) }()
	for _, j := range []Job{v, i} {
		a, err := s.awaitMedia(ctx, j, 5*time.Second)
		if err != nil || a.Status != "ready" || a.Bytes <= 0 || a.Backend != "local" {
			stop()
			<-done
			t.Fatal("archive failed", a, err)
		}
	}
	stop()
	<-done
	if downloads.Load() != 2 {
		t.Fatal("duplicate or missing downloads")
	}
	g.media = &http.Client{Transport: mediaTransport(func(*http.Request) (*http.Response, error) {
		t.Error("upstream was contacted after archival")
		return nil, errors.New("source expired")
	})}
	api := g.handler()
	hit := func(method, path, key, byteRange string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, nil)
		if key != "" {
			r.Header.Set("Authorization", "Bearer "+key)
		}
		if byteRange != "" {
			r.Header.Set("Range", byteRange)
		}
		w := httptest.NewRecorder()
		api.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s: got %d: %s", method, w.Code, w.Body.String())
		}
		return w
	}
	view := hit("GET", "/v1/videos/"+v.ID, "app-key", "", 200)
	if err = json.Unmarshal(view.Body.Bytes(), &rep); err != nil || rep.Status != "completed" || rep.MediaStatus != "ready" || !strings.HasPrefix(rep.URL, "https://files.example.test/v1/media/") || bytes.Contains(view.Body.Bytes(), []byte("provider.invalid")) {
		t.Fatal("bad public representation")
	}
	r := hit("GET", rep.URL, "", "bytes=4-7", 206)
	if r.Body.String() != "ftyp" || r.Header().Get("Content-Type") != "video/mp4" || !strings.HasPrefix(r.Header().Get("Content-Range"), "bytes 4-7/") {
		t.Fatal("invalid shared video range")
	}
	if r := hit("HEAD", rep.URL, "", "", 200); r.Body.Len() != 0 || r.Header().Get("Content-Length") == "" {
		t.Fatal("invalid HEAD")
	}
	if r := hit("GET", "/v1/videos/"+v.ID+"/content", "app-key", "", 200); !bytes.Equal(r.Body.Bytes(), mp4) {
		t.Fatal("invalid authenticated copy")
	}
	u, _ := url.Parse(rep.URL)
	q := u.Query()
	q.Set("project", "other")
	u.RawQuery = q.Encode()
	hit("GET", u.String(), "", "", 403)
	u, _ = url.Parse(rep.URL)
	q = u.Query()
	q.Set("expires", "1")
	u.RawQuery = q.Encode()
	hit("GET", u.String(), "", "", 403)
	im := imageDownloadURL(httptest.NewRequest("GET", "http://api.test", nil), "demo", i.ID, imageOutput{response: "url", format: "jpeg", compression: 80}, time.Now().Add(time.Hour).Unix(), sha256.Sum256([]byte("app-key")), "")
	imageResp := hit("GET", im, "", "", 200)
	if imageResp.Header().Get("Content-Type") != "image/jpeg" || len(imageResp.Body.Bytes()) < 3 || imageResp.Body.Bytes()[0] != 0xff {
		t.Fatal("stored image was not rendered as requested")
	}
	c := console{g: &g}
	mux := http.NewServeMux()
	c.mediaShareRoutes(mux)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("POST", "/admin/api/jobs/"+i.ID+"/share", nil))
	var link mediaShare
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &link) != nil || link.ExpiresAt <= time.Now().Unix() {
		t.Fatal("invalid admin share")
	}
	if body := hit("GET", link.URL, "", "", 200).Body.Bytes(); !bytes.Equal(body, pic.Bytes()) {
		t.Fatal("admin shared the wrong original")
	}
}

func TestPublicBucketVideoResultAndShare(t *testing.T) {
	s, err := openStore(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, err = s.db.Exec(`INSERT INTO media_storage_profiles(id,backend,bucket,public_object_url) VALUES
		(2,'s3','first','https://media.example'),(3,'s3','second','https://other.example');
		UPDATE media_settings SET profile_id=2, proxy_videos=1`)
	if err != nil {
		t.Fatal(err)
	}
	j := completedMediaJob(t, s, "video", "video_public")
	g := gateway{store: s, projects: map[[32]byte]project{sha256.Sum256([]byte("app-key")): {ID: "demo"}}}
	getVideo := func() map[string]any {
		t.Helper()
		r := httptest.NewRequest("GET", "/v1/videos/"+j.ID, nil)
		r.Header.Set("Authorization", "Bearer app-key")
		w := httptest.NewRecorder()
		g.handler().ServeHTTP(w, r)
		var result map[string]any
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil {
			t.Fatalf("video: %d %s", w.Code, w.Body)
		}
		return result
	}
	if result := getVideo(); result["status"] != "in_progress" || result["url"] != nil {
		t.Fatal("published before archival", result)
	}
	if _, err := s.db.Exec(`UPDATE media_settings SET profile_id=3;
		UPDATE media_archives SET ready=1,object_key='video/abc.webm',content_type='video/webm' WHERE job_id=?`, j.ID); err != nil {
		t.Fatal(err)
	}
	const direct = "https://media.example/video/abc.webm"
	if result := getVideo(); result["url"] != direct || result["url_type"] != "public_object" || result["expires_at"] != nil || result["mime_type"] != "video/webm" {
		t.Fatal("incorrect public video result", result)
	}
	c := console{g: &g}
	mux := http.NewServeMux()
	c.mediaShareRoutes(mux)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("POST", "/admin/api/jobs/"+j.ID+"/share", nil))
	var link mediaShare
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &link) != nil || link.URL != direct || link.URLType != "public_object" || link.ExpiresAt != 0 {
		t.Fatalf("incorrect admin share: %d %s", w.Code, w.Body)
	}
}

func TestMediaArchiveHistoricalSelectionAndRetry(t *testing.T) {
	ctx := context.Background()
	s, err := openStore(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	i := completedMediaJob(t, s, "image", "img_older")
	v := completedMediaJob(t, s, "video", "video_older")
	if _, err = s.db.Exec("UPDATE media_settings SET proxy_images=1"); err != nil {
		t.Fatal(err)
	}
	if a, err := s.mediaForJob(ctx, v, true); err != nil || a.Status != "off" {
		t.Fatal("video unexpectedly selected", a, err)
	}
	if _, err := s.claimMedia(ctx); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("settings proactively enqueued an old job")
	}
	if a, err := s.mediaForJob(ctx, i, false); err != nil || a.Status != "available" {
		t.Fatal(a, err)
	}
	_, err = s.mediaForJob(ctx, i, true)
	if err != nil {
		t.Fatal(err)
	}
	first, err := s.claimMedia(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.claimMedia(ctx); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("duplicate transfer lease")
	}
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewGray(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	// The PNG admits a header but its pixels have been truncated in transit.
	g := gateway{store: s, media: &http.Client{Transport: mediaTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(b.Bytes()[:33]))}, nil
	})}}
	g.copyLeasedMedia(ctx, first)
	a, err := s.readArchive(ctx, i.ID)
	if err != nil || a.Status != "retrying" || a.Attempts != 1 || a.key != "" || strings.Contains(a.Message, "diagnostic") {
		t.Fatal("unsafe or partial publish", a, err)
	}
	if _, err = s.claimMedia(ctx); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("failed copy ignored backoff")
	}
	// Simulate an old, broken destination and explicitly request the new one.
	if _, err = s.db.Exec(`INSERT INTO media_storage_profiles(id,backend) VALUES(2,'s3');
		UPDATE media_archives SET profile_id=2 WHERE ready=0`); err != nil {
		t.Fatal(err)
	}
	if err = s.retryMediaAtCurrentDestination(ctx, i); err != nil {
		t.Fatal(err)
	}
	next, err := s.claimMedia(ctx)
	if err != nil || first.token == next.token || next.profileID != 1 {
		t.Fatal("retry lease missing", err)
	}
	g.media = &http.Client{Transport: mediaTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(b.Bytes()))}, nil
	})}
	g.copyLeasedMedia(ctx, next)
	if a, err := s.readArchive(ctx, i.ID); err != nil || a.Status != "ready" || a.Bytes != int64(b.Len()) {
		t.Fatal("retry failed", a, err)
	}
}
