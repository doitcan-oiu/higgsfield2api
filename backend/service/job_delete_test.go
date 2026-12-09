package service

import (
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"higgsfield2api/backend/adminrepo"
)

func TestJobDeletionAndIdempotency(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "jobs.db")
	s, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	g := &gateway{store: s}
	repo, err := adminrepo.Open(ctx, s.db)
	if err != nil {
		t.Fatal(err)
	}
	handler := (&console{g: g, repo: repo}).routes()
	remove := func(id string, status int) {
		t.Helper()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/admin/api/jobs/"+id, nil))
		if w.Code != status {
			t.Fatalf("DELETE %s: got %d, want %d: %s", id, w.Code, status, w.Body.String())
		}
	}
	const key = "old-client-key"
	j, _, err := s.Reserve(ctx, Job{ID: "img_delete", Kind: "image", OwnerID: "demo", Model: "test"}, key, "original", []string{"account"}, 3, 4)
	if err != nil {
		t.Fatal(err)
	}
	remove(j.ID, 409)
	if err := s.Fail(ctx, j.OwnerID, j.ID, "failed"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("INSERT INTO job_media_writers(token,job_id,expires_at) VALUES ('busy',?,unixepoch()+10)", j.ID); err != nil {
		t.Fatal(err)
	}
	remove(j.ID, 409)
	if _, err := s.Get(ctx, j.OwnerID, j.ID); err != nil {
		t.Fatal("a busy response fenced the existing job", err)
	}
	if _, err := s.db.Exec("DELETE FROM job_media_writers WHERE token='busy'"); err != nil {
		t.Fatal(err)
	}
	other := completedMediaJob(t, s, "video", "video_keep")
	remove(j.ID, 204)
	remove(j.ID, 204)
	if _, err := s.Get(ctx, j.OwnerID, j.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("deleted job remains available", err)
	}
	if _, err := s.Get(ctx, other.OwnerID, other.ID); err != nil {
		t.Fatal(err)
	}
	if err := repo.Record(ctx, "warn", "poll.retry", "late event", "", j.ID); err != nil {
		t.Fatal(err)
	}
	var gone, kept int
	if err := s.db.QueryRow("SELECT count(*) FILTER (WHERE job_id=?),count(*) FILTER (WHERE job_id=?) FROM admin_events", j.ID, other.ID).Scan(&gone, &kept); err != nil || gone != 0 || kept == 0 {
		t.Fatalf("incorrect event cleanup: deleted=%d other=%d err=%v", gone, kept, err)
	}
	again, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	j.ID = "img_replay"
	if _, fresh, err := again.Reserve(ctx, j, key, "original", []string{"account"}, 3, 4); fresh || !errors.Is(err, errDeletedJobKey) {
		t.Fatal("deleted job could be billed again", fresh, err)
	}
	j.OwnerID = "other-project"
	if _, fresh, err := again.Reserve(ctx, j, key, "original", []string{"account"}, 3, 4); !fresh || err != nil {
		t.Fatal("deleted key affected another project", fresh, err)
	}
}

func TestJobDeletionResumesAfterStorageFailure(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "jobs.db")
	s, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	j := completedMediaJob(t, s, "video", "video_retry_delete")
	key := jobMediaPrefix(j) + ".mp4"
	if _, err := s.db.Exec("INSERT INTO job_media_objects(job_id,profile_id,object_key) VALUES(?,999,?)", j.ID, key); err != nil {
		t.Fatal(err)
	}
	if err := (&gateway{store: s}).deleteJob(ctx, j.ID); !errors.Is(err, errJobMediaDelete) {
		t.Fatal("expected storage failure", err)
	}
	var retained bool
	if err := s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM jobs j JOIN job_deletions d ON j.id=d.job_id JOIN job_media_objects o ON j.id=o.job_id WHERE j.id=?)", j.ID).Scan(&retained); err != nil || !retained {
		t.Fatal("lost deletion inventory on storage failure", err)
	}
	next, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if _, err := next.db.Exec("UPDATE job_media_objects SET profile_id=1 WHERE job_id=?", j.ID); err != nil {
		t.Fatal(err)
	}
	if err := (&gateway{store: next}).deleteJob(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := next.db.QueryRow("SELECT count(*) FROM jobs WHERE id=?", j.ID).Scan(&count); err != nil || count != 0 {
		t.Fatal("deletion did not finish after restart", count, err)
	}
}

func TestJobDeletionConcurrentGateways(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "jobs.db")
	first, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	j := completedMediaJob(t, first, "video", "video_shared_db")
	start := make(chan struct{})
	results := make(chan error, 8)
	for i := 0; i < cap(results); i++ {
		db := first
		if i%2 != 0 {
			db = second
		}
		go func() {
			<-start
			results <- (&gateway{store: db}).deleteJob(ctx, j.ID)
		}()
	}
	close(start)
	for i := 0; i < cap(results); i++ {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if _, err := first.Get(ctx, j.OwnerID, j.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("deleted job still available on another connection", err)
	}
}
