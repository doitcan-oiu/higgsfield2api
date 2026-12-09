package adminrepo

import (
	"context"
	"database/sql"
	"testing"
)

func createArchiveFixture(t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.Exec(`CREATE TABLE media_archives(job_id TEXT PRIMARY KEY, ready INTEGER DEFAULT 0,
		failures INTEGER DEFAULT 0, size_bytes INTEGER DEFAULT 0, due_at INTEGER DEFAULT 0)`); err != nil {
		t.Fatal(err)
	}
}

func TestMediaTotalsFollowArchiveLifecycle(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	run := func(query string) {
		t.Helper()
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	createArchiveFixture(t, db)
	run(`CREATE TABLE jobs(id TEXT PRIMARY KEY, kind TEXT, account_id TEXT, status TEXT, created_at INTEGER);
		INSERT INTO jobs VALUES ('i1','image','a','completed',1),('i2','image','a','completed',2),
			('v1','video','a','completed',3),('v2','video','a','completed',4);
		INSERT INTO media_archives(job_id,ready,size_bytes,failures)
			VALUES ('i1',1,1024,2),('v1',0,0,1),('i2',0,0,0);`)
	repo, err := Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	check := func(image, video MediaTotals) {
		t.Helper()
		got, err := repo.MediaTotals(ctx)
		if err != nil || len(got) != 2 || got["image"] != image || got["video"] != video {
			t.Fatalf("got %+v (%v), want image=%+v video=%+v", got, err, image, video)
		}
	}
	image := MediaTotals{Files: 1, Bytes: 1024, Pending: 1}
	check(image, MediaTotals{Retrying: 1})
	run(`INSERT INTO media_archives(job_id) VALUES ('v2');
		INSERT OR IGNORE INTO media_archives(job_id) VALUES ('v2');
		UPDATE media_archives SET due_at=88 WHERE job_id='v2';
		UPDATE media_archives SET failures=2 WHERE job_id='v1';`)
	check(image, MediaTotals{Pending: 1, Retrying: 1})
	run(`UPDATE media_archives SET failures=1 WHERE job_id='i2';
		UPDATE media_archives SET failures=0 WHERE job_id='v1';
		UPDATE media_archives SET ready=1,size_bytes=3072 WHERE job_id='v2';`)
	image = MediaTotals{Files: 1, Bytes: 1024, Retrying: 1}
	video := MediaTotals{Files: 1, Bytes: 3072, Pending: 1}
	check(image, video)
	run(`BEGIN; DELETE FROM media_archives WHERE job_id='i1'; ROLLBACK;`)
	if _, err := Open(ctx, db); err != nil {
		t.Fatal(err)
	}
	check(image, video)
	run(`DELETE FROM media_archives WHERE job_id='i1';
		UPDATE media_archives SET ready=1,size_bytes=37 WHERE job_id='i2';`)
	check(MediaTotals{Files: 1, Bytes: 37}, video)
}
