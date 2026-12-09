package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestMediaSettingsProfilesAndAdminContract(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "media.db")
	db, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := config{PerAccount: 1, Global: 2, PollSeconds: 8}
	if err := db.InitPolicy(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	g := gateway{store: db, cfg: cfg}
	handler, manager, err := buildConsole(&g, "admin-test-fixture-media-local-testing-123", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	var cookie *http.Cookie
	const api = "/admin/api/settings/media"
	call := func(method, path, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "http://local.test"+path, strings.NewReader(body))
		r.Header.Set("Origin", "http://local.test")
		r.Header.Set("Content-Type", "application/json")
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: got %d want %d: %s", method, path, w.Code, want, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "PRIVATE-FIXTURE-") {
			t.Fatal("credentials exposed in admin response")
		}
		return w
	}
	call("GET", api, "", 401)
	cookie = call("POST", "/admin/api/session", `{"key":"admin-test-fixture-media-local-testing-123"}`, 200).Result().Cookies()[0]
	var view mediaSettingsView
	read := func(w *httptest.ResponseRecorder) {
		t.Helper()
		if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
			t.Fatal(err)
		}
	}
	read(call("GET", api, "", 200))
	if view.Revision != 1 || view.Backend != "local" || view.ProxyImages || view.ProxyVideos || view.S3.CredentialsConfigured {
		t.Fatal("incorrect initial storage configuration")
	}
	change := map[string]any{"revision": int64(1), "backend": "s3", "proxy_images": true, "proxy_videos": false, "public_base_url": "https://Media.Example/"}
	s3 := map[string]any{"endpoint": "https://s3.example", "region": "us-east-1", "bucket": "bucket-one", "path_style": false, "access_key": "PRIVATE-FIXTURE-ID", "secret_key": "PRIVATE-FIXTURE-SECRET"}
	change["s3"] = s3
	update := func(want int) {
		t.Helper()
		b, err := json.Marshal(change)
		if err != nil {
			t.Fatal(err)
		}
		w := call("PUT", api, string(b), want)
		if want == 200 {
			read(w)
			change["revision"] = view.Revision
		}
	}
	for _, invalid := range []string{"http://bucket.example", "https://bucket.example/path", "https://user@bucket.example", "https://bucket.example/?q=x"} {
		s3["public_object_url"] = invalid
		update(400)
	}
	s3["public_object_url"] = "https://Objects.Example/"
	update(200)
	if view.Revision != 2 || view.PublicBaseURL != "https://media.example" || view.S3.PublicObjectURL != "https://objects.example" || !view.ProxyImages || view.ProxyVideos || !view.S3.CredentialsConfigured {
		t.Fatal("incorrect active settings")
	}
	current := func() (mediaSettings, mediaStorageProfile) {
		t.Helper()
		c, e := db.mediaSettings(ctx)
		if e != nil {
			t.Fatal(e)
		}
		p, e := db.mediaStorageProfile(ctx, c.ProfileID)
		if e != nil {
			t.Fatal(e)
		}
		return c, p
	}
	first, _ := current()
	change["revision"] = int64(1)
	update(409)
	change["revision"] = int64(2)
	s3["access_key"] = ""
	s3["secret_key"] = ""
	delete(s3, "public_object_url") // Older clients omit this property.
	s3["endpoint"] = "https://different.example"
	update(400)
	if c, _ := current(); c.Revision != 2 || c.ProfileID != first.ProfileID {
		t.Fatal("invalid endpoint change was committed")
	}
	s3["endpoint"] = "https://s3.example"
	s3["secret_key"] = "PRIVATE-FIXTURE-ROTATED"
	update(200)
	if c, p := current(); c.ProfileID != first.ProfileID || p.PublicObjectURL != "https://objects.example" || p.SecretKey != "PRIVATE-FIXTURE-ROTATED" || p.AccessKey != "PRIVATE-FIXTURE-ID" {
		t.Fatal("credential rotation failed")
	}
	s3["bucket"] = "bucket-two"
	s3["access_key"] = "PRIVATE-FIXTURE-ID2"
	s3["secret_key"] = "PRIVATE-FIXTURE-SECRET2"
	update(200)
	second, _ := current()
	if second.ProfileID == first.ProfileID || view.S3.PublicObjectURL != "" {
		t.Fatal("overwrote previous destination")
	}
	old, err := db.mediaStorageProfile(ctx, first.ProfileID)
	if err != nil || old.Bucket != "bucket-one" || old.SecretKey != "PRIVATE-FIXTURE-ROTATED" {
		t.Fatal("lost historic storage profile")
	}
	change["backend"] = "local"
	delete(change, "s3")
	change["proxy_images"] = false
	change["proxy_videos"] = true
	update(200)
	if c, p := current(); p.Backend != "local" || c.ProxyImages || !c.ProxyVideos || !view.S3.CredentialsConfigured {
		t.Fatal("local destination or independent toggles were not preserved")
	}
	change["backend"] = "s3"
	s3["bucket"] = "bucket-one"
	s3["access_key"] = ""
	s3["secret_key"] = ""
	change["s3"] = s3
	update(200)
	if c, p := current(); c.ProfileID != first.ProfileID || p.AccessKey != "PRIVATE-FIXTURE-ID" || p.SecretKey != "PRIVATE-FIXTURE-ROTATED" {
		t.Fatal("returning to historic bucket retained unrelated credentials")
	}
	read(call("GET", api, "", 200))
	if !view.ProxyVideos || view.ProxyImages || view.S3.Bucket != "bucket-one" || view.S3.PublicObjectURL != "https://objects.example" {
		t.Fatal("saved settings not reflected in fresh GET")
	}
	s3["public_object_url"] = ""
	update(200)
	if _, p := current(); p.PublicObjectURL != "" {
		t.Fatal("explicitly clearing the public URL did not restore signed gateway links")
	}
	if log := call("GET", "/admin/api/logs?q=media.storage.updated", "", 200); !strings.Contains(log.Body.String(), "media.storage.updated") {
		t.Fatal("no audit event for storage settings")
	}
}

func TestPublicObjectURLMigration(t *testing.T) {
	s, err := openStore(filepath.Join(t.TempDir(), "media.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// Preserve the previous installation's profile IDs and archived destinations.
	if _, err = s.db.Exec(`ALTER TABLE media_storage_profiles DROP COLUMN public_object_url;
		INSERT INTO media_storage_profiles(id,backend,endpoint,bucket,region) VALUES(2,'s3','https://s3.example','existing','auto')`); err != nil {
		t.Fatal(err)
	}
	if err = s.initMediaSettings(); err != nil {
		t.Fatal(err)
	}
	p, err := s.mediaStorageProfile(t.Context(), 2)
	if err != nil || p.Bucket != "existing" || p.PublicObjectURL != "" {
		t.Fatalf("invalid migrated storage destination: bucket %q, public URL %q, err %v", p.Bucket, p.PublicObjectURL, err)
	}
}

func TestMediaSettingOrigins(t *testing.T) {
	for _, s := range []string{"https://user:password@example.com", "https://example.com/path", "https://example.com?q=secret", "https://example.com/#f", "ftp://example.com", "//example.com", "http://localhost:0", "https://foo\n.example"} {
		if _, e := mediaOrigin(s); e == nil {
			t.Errorf("accepted invalid origin %q", s)
		}
	}
	for _, s := range []string{"http://minio:9000", "https://share.example", "http://[::1]:9000"} {
		out, e := mediaOrigin(s)
		if e != nil || out != s {
			t.Errorf("rejected valid origin %q", s)
		}
	}
}
