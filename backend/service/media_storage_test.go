package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

func stagedMedia(t *testing.T, data []byte) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "staged")
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestLocalMediaStorePublishesStagedFile(t *testing.T) {
	root := t.TempDir()
	staging := filepath.Join(root, ".staging")
	if err := os.Mkdir(staging, 0700); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(staging, "transfer-123")
	key := "video/job.mp4"
	profile := mediaStorageProfile{Backend: "local"}
	ctx := context.Background()
	publish := func() error { return putMedia(ctx, profile, root, key, src, "video/mp4") }
	dst := filepath.Join(root, key)
	for _, data := range []string{"complete initial video", "complete replacement video"} {
		if err := os.WriteFile(src, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		before, err := os.Stat(src)
		if err != nil {
			t.Fatal(err)
		}
		if err := publish(); err != nil {
			t.Fatal(err)
		}
		after, err := os.Stat(dst)
		if err != nil || !os.SameFile(before, after) {
			t.Fatalf("expected same inode after atomic publish: %v", err)
		}
		if _, err := os.Stat(src); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("staging name survived publication: %v", err)
		}
		got, err := os.ReadFile(dst)
		if err != nil || string(got) != data {
			t.Fatalf("incorrect published content: %v", err)
		}
	}
	if err := os.Symlink(stagedMedia(t, []byte("outside")), src); err != nil {
		t.Fatal(err)
	}
	if err := publish(); err == nil {
		t.Fatal("published a symlink in the staging directory")
	}
	if got, err := os.ReadFile(dst); err != nil || string(got) != "complete replacement video" {
		t.Fatal("failed publish damaged existing video", err)
	}
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, []byte("outside the next root"), 0600); err != nil {
		t.Fatal(err)
	}
	otherRoot := t.TempDir()
	if err := os.Symlink(staging, filepath.Join(otherRoot, ".staging")); err != nil {
		t.Fatal(err)
	}
	if err := putMedia(ctx, profile, otherRoot, key, filepath.Join(otherRoot, ".staging", "transfer-123"), "video/mp4"); err == nil {
		t.Fatal("accepted symlink staging directory")
	}
}

func TestLocalMediaStore(t *testing.T) {
	root := t.TempDir()
	profile := mediaStorageProfile{Backend: "local"}
	key := "project/ab.mp4"
	ctx := context.Background()
	src := stagedMedia(t, []byte("0123456789"))
	if err := putMedia(ctx, profile, root, key, src, "video/mp4"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, []byte("changed staging source"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, window     string
		code               int
		length             int64
		contentRange, body string
	}{
		{"GET", "", 200, 10, "", "0123456789"},
		{"GET", "bytes=2-4", 206, 3, "bytes 2-4/10", "234"},
		{"GET", "bytes=7-", 206, 3, "bytes 7-9/10", "789"},
		{"GET", "bytes=-2", 206, 2, "bytes 8-9/10", "89"},
		{"GET", "bytes=9-99", 206, 1, "bytes 9-9/10", "9"},
		{"GET", "bytes=15-", 416, 0, "bytes */10", ""},
		{"GET", "bytes=5-2", 416, 0, "bytes */10", ""},
		{"GET", "bytes=0-1,4-5", 416, 0, "bytes */10", ""},
		{"HEAD", "", 200, 10, "", ""},
		{"HEAD", "bytes=-3", 206, 3, "bytes 7-9/10", ""},
	} {
		r, err := openMedia(ctx, profile, root, key, tc.method, tc.window)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(r.Body)
		r.Body.Close()
		if err != nil || r.StatusCode != tc.code || r.ContentLength != tc.length || r.Header.Get("Content-Range") != tc.contentRange || string(body) != tc.body || r.Header.Get("Content-Type") != "video/mp4" {
			t.Errorf("%s %s: status=%d, length=%d, range=%s body=%q err=%v", tc.method, tc.window, r.StatusCode, r.ContentLength, r.Header.Get("Content-Range"), body, err)
		}
	}
	if err := putMedia(ctx, profile, root, key, src, "image/png"); err == nil {
		t.Fatal("accepted type spoofing")
	}
	for _, bad := range []string{"/etc/passwd.mp4", "a/../b.mp4", "a//b.mp4", "a%2Fb.mp4", "folder/run.html"} {
		if _, err := openMedia(ctx, profile, root, bad, "GET", ""); err == nil {
			t.Fatalf("accepted unsafe key %q", bad)
		}
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "elsewhere")); err != nil {
		t.Fatal(err)
	}
	if err := putMedia(ctx, profile, root, "elsewhere/ab.mp4", src, "video/mp4"); err == nil {
		t.Fatal("wrote through symlink outside volume")
	}
	if _, err := openMedia(ctx, profile, root, "project/missing.mp4", "GET", ""); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing file: %v", err)
	}
}

func TestPublicSVGDownload(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.Header.Get("Content-Disposition") != "attachment" || r.Header.Get("Content-Type") != "image/svg+xml" {
			t.Error("public SVG did not carry download metadata")
		}
		w.Header().Set("ETag", `"stored"`)
	}))
	defer server.Close()
	p := mediaStorageProfile{Backend: "s3", Endpoint: server.URL, Region: "auto", Bucket: "fixture", PathStyle: true,
		AccessKey: "fixture-id", SecretKey: "fixture-secret", PublicObjectURL: "https://media.example"}
	const key = "image/art.download.svg"
	err := putMedia(context.Background(), p, "", key, stagedMedia(t, []byte("<svg/>")), "image/svg+xml")
	if err != nil {
		t.Fatal(err)
	}
	if objectPublicURL(p, key) != "https://media.example/"+key || objectPublicURL(p, "image/legacy.svg") != "" {
		t.Fatal("incorrect direct link for SVG download")
	}
}

func TestS3MediaStore(t *testing.T) {
	data := []byte("abcdef")
	var received []byte
	var heads atomic.Int32
	dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("followed storage redirect"); w.WriteHeader(500) }))
	defer dest.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/fixture/project/ab.png" || !strings.Contains(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=fixture-access/") || r.Header.Get("X-Amz-Date") == "" {
			t.Errorf("unexpected path or signature")
		}
		if r.Header.Get("Cookie") != "" || r.Header.Get("X-Worker-ID") != "" {
			t.Error("forwarded unrelated credentials")
		}
		switch r.Method {
		case "PUT":
			got, err := io.ReadAll(r.Body)
			if err != nil || !bytes.Equal(got, data) || r.ContentLength != int64(len(data)) || r.Header.Get("Content-Type") != "image/png" {
				t.Error("incorrect PUT body, content type or length")
			}
			received = got
			w.Header().Set("ETag", `"test"`)
		case "HEAD":
			heads.Add(1)
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.Header().Set("ETag", `"test"`)
		case "GET":
			switch r.Header.Get("Range") {
			case "bytes=1-2":

				w.Header().Set("Content-Range", "bytes 1-2/6")
				w.Header().Set("Content-Length", "2")
				w.WriteHeader(206)
				_, _ = w.Write(received[1:3])
			case "bytes=3-3":
				http.Redirect(w, r, dest.URL, 307)
			case "bytes=4-4":
				w.WriteHeader(403)
				_, _ = io.WriteString(w, "<Error><Code>AccessDenied</Code><Message>fixture-server-secret</Message></Error>")
			default:
				_, _ = w.Write(received)
			}
		}
	}))
	defer server.Close()
	profile := mediaStorageProfile{Backend: "s3", Endpoint: server.URL, Region: "auto", Bucket: "fixture", AccessKey: "fixture-access", SecretKey: "fixture-secret", PathStyle: true}
	ctx := context.Background()
	key := "project/ab.png"
	err := putMedia(ctx, profile, "", key, stagedMedia(t, data), "image/png")
	if err != nil {
		t.Fatal(err)
	}
	r, err := openMedia(ctx, profile, "", key, "GET", "bytes=1-2")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(r.Body)
	r.Body.Close()
	if err != nil || !bytes.Equal(body, []byte("bc")) || r.StatusCode != 206 || r.Header.Get("Content-Range") != "bytes 1-2/6" {
		t.Fatal("invalid S3 range result", err)
	}
	if heads.Load() != 0 {
		t.Fatal("satisfiable range required an extra object lookup")
	}
	for _, window := range []string{"bytes=3-3", "bytes=4-4"} {
		r, err = openMedia(ctx, profile, "", key, "GET", window)
		if err == nil {
			r.Body.Close()
			t.Fatal("expected rejected retrieval")
		}
		if strings.Contains(err.Error(), "fixture") || strings.Contains(err.Error(), server.URL) {
			t.Fatal("error disclosed storage configuration")
		}
	}
}
