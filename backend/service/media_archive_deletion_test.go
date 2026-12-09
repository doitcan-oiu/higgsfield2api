package service

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestMediaDeletionFencesUploadsAndKeepsUnrelatedFiles(t *testing.T) {
	s, err := openStore(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	g := gateway{store: s}
	ctx := t.Context()
	if _, err := s.db.Exec("UPDATE media_settings SET proxy_images=1"); err != nil {
		t.Fatal(err)
	}
	job := completedMediaJob(t, s, "image", "delete")
	p := mediaStorageProfile{ID: 1, Backend: "local"}
	original := jobMediaPrefix(job) + ".png"
	unrelated := jobMediaPrefix(Job{ID: "keep", Kind: "image", OwnerID: job.OwnerID}) + ".png"
	if err := os.MkdirAll(filepath.Join(s.mediaRoot, "image"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.mediaRoot, unrelated), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := g.deleteJobMedia(ctx, job); !errors.Is(err, errJobMediaBusy) {
		t.Fatalf("unmarked job allowed cleanup: %v", err)
	}
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- s.writeJobMedia(ctx, job, p, original, func(context.Context) error {
			close(started)
			<-release
			return os.WriteFile(filepath.Join(s.mediaRoot, original), []byte("done"), 0600)
		})
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("upload was not admitted: %v", err)
	}
	_, err = s.db.Exec("INSERT INTO job_deletions(job_id) VALUES(?)", job.ID)
	if err == nil && !errors.Is(g.deleteJobMedia(ctx, job), errJobMediaBusy) {
		t.Error("cleanup passed an active writer")
	}
	if err == nil {
		err = s.writeJobMedia(ctx, job, p, original, func(context.Context) error {
			t.Error("new write started after deletion began")
			return nil
		})
		if !errors.Is(err, errJobMediaBusy) {
			t.Errorf("unexpected admission result: %v", err)
		}
	} else {
		t.Error(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("INSERT INTO job_media_objects VALUES(?,?,?)", job.ID, p.ID, unrelated); err != nil {
		t.Fatal(err)
	}
	if err := g.deleteJobMedia(ctx, job); err == nil {
		t.Fatal("accepted a foreign object key")
	}
	if _, err := s.db.Exec("DELETE FROM job_media_objects WHERE object_key=?", unrelated); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := g.deleteJobMedia(ctx, job); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(s.mediaRoot, original)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("original survived cleanup", err)
	}
	if got, err := os.ReadFile(filepath.Join(s.mediaRoot, unrelated)); err != nil || string(got) != "keep" {
		t.Fatal("cleanup removed an unrelated file", err)
	}
}

func TestR2JobMediaDeletionRetriesAndCoversHistoricalVariants(t *testing.T) {
	for _, mode := range []string{"historical", "indexed"} {
		t.Run(mode, func(t *testing.T) {
			s, err := openStore(filepath.Join(t.TempDir(), "jobs.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			g := gateway{store: s}
			job := completedMediaJob(t, s, "image", "photo")
			original := jobMediaPrefix(job) + ".webp"
			png, _ := imageVariantKey(original, job.Size, imageOutput{format: "png", compression: 100})
			jpeg, _ := imageVariantKey(original, job.Size, imageOutput{format: "jpeg", compression: 17})
			var mu sync.Mutex
			objects := map[string]bool{original: true, png: true, jpeg: true, "keep.webp": true}
			reject := true
			mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || !r.URL.Query().Has("delete") || r.URL.Path != "/images" {
					t.Errorf("unexpected R2 request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(400)
					return
				}
				var batch struct {
					Keys []string `xml:"Object>Key"`
				}
				if err := xml.NewDecoder(r.Body).Decode(&batch); err != nil {
					t.Error(err)
					w.WriteHeader(400)
					return
				}
				want := 103 // Original plus all possible unindexed variants.
				if mode == "indexed" {
					want = 3
				}
				if len(batch.Keys) != want {
					t.Errorf("got %d keys, want %d", len(batch.Keys), want)
				}
				mu.Lock()
				defer mu.Unlock()
				for _, key := range batch.Keys {
					if !reject || key != jpeg {
						delete(objects, key)
					}
				}
				w.Header().Set("Content-Type", "application/xml")
				if reject {
					reject = false
					_, _ = io.WriteString(w, "<DeleteResult><Error><Key>"+jpeg+"</Key><Code>AccessDenied</Code></Error></DeleteResult>")
				} else {
					_, _ = io.WriteString(w, "<DeleteResult/>")
				}
			}))
			defer mock.Close()
			_, err = s.db.Exec(`INSERT INTO media_storage_profiles(id,backend,endpoint,region,bucket,path_style,access_key,secret_key)
				VALUES(2,'s3',?,'auto','images',1,'fixture','fixture')`, mock.URL)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec("INSERT INTO media_archives(job_id,profile_id,ready,object_key) VALUES(?,2,1,?)", job.ID, original); err != nil {
				t.Fatal(err)
			}
			if mode == "indexed" {
				for _, key := range []string{original, png, jpeg} {
					if _, err := s.db.Exec("INSERT INTO job_media_objects VALUES(?,2,?)", job.ID, key); err != nil {
						t.Fatal(err)
					}
				}
			}
			if _, err := s.db.Exec("INSERT INTO job_deletions VALUES(?)", job.ID); err != nil {
				t.Fatal(err)
			}
			if err := g.deleteJobMedia(t.Context(), job); err == nil {
				t.Fatal("partial R2 failure was reported as complete")
			}
			if err := g.deleteJobMedia(t.Context(), job); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(objects) != 1 || !objects["keep.webp"] {
				t.Fatalf("unexpected surviving objects: %v", objects)
			}
		})
	}
}
