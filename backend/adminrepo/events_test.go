package adminrepo

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func TestDeleteEventsOnlyRemovesRequestedRows(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err = db.Exec("CREATE TABLE jobs(id TEXT PRIMARY KEY, status TEXT,account_id TEXT,created_at INTEGER,kind TEXT NOT NULL DEFAULT 'video',credits_used REAL)"); err != nil {
		t.Fatal(err)
	}
	createArchiveFixture(t, db)
	repo, err := Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO jobs(id,status,account_id,created_at) VALUES ('video_1','queued','a',1)"); err != nil {
		t.Fatal(err)
	}
	for _, event := range []string{"one", "two", "three"} {
		if err := repo.Record(ctx, "info", event, event, "a", "video_1"); err != nil {
			t.Fatal(err)
		}
	}
	for _, ids := range [][]int64{nil, {}, {1, -1}, make([]int64, MaxEventDeletion+1)} {
		if _, err := repo.DeleteEvents(ctx, ids); !errors.Is(err, ErrEventIDs) {
			t.Fatalf("unexpected validation result: %v", err)
		}
	}
	ids := []int64{1, 2, 2, 40}
	if count, err := repo.DeleteEvents(ctx, ids); err != nil || count != 2 {
		t.Fatalf("first delete: %d, %v", count, err)
	}
	if count, err := repo.DeleteEvents(ctx, ids); err != nil || count != 0 {
		t.Fatalf("repeat delete: %d, %v", count, err)
	}
	rows, err := repo.Events(ctx, Filters{Page: 1, Limit: 20})
	if err != nil || rows.Total != 2 || rows.Items[0].Event != "three" || rows.Items[1].Event != "two" {
		t.Fatalf("remaining events: %+v, %v", rows, err)
	}
	var status string
	if err := db.QueryRow("SELECT status FROM jobs WHERE id='video_1'").Scan(&status); err != nil || status != "queued" {
		t.Fatalf("job changed: %s %v", status, err)
	}
}

func TestImageAndLegacyVideoJobsInConsole(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`CREATE TABLE jobs (
		id TEXT PRIMARY KEY, owner_id TEXT DEFAULT 'pool', account_id TEXT DEFAULT 'a',
		model TEXT, seconds TEXT, size TEXT, image_requested_size TEXT DEFAULT '', status TEXT DEFAULT 'queued', progress INTEGER DEFAULT 0,
		created_at INTEGER, completed_at INTEGER DEFAULT 0, error TEXT DEFAULT '', kind TEXT DEFAULT 'video', credits_used REAL
	);
	INSERT INTO jobs(id,model,seconds,size,created_at) VALUES ('video_1','seedance_2_0','5','1280x720',1);
	CREATE TRIGGER admin_job_status AFTER UPDATE OF status ON jobs BEGIN
		INSERT INTO admin_events(event_time,level,event,message,account_id,job_id)
		VALUES(0,'info','job.completed','视频生成完成',NEW.account_id,NEW.id);
	END;`)
	if err != nil {
		t.Fatal(err)
	}
	createArchiveFixture(t, db)
	repo, err := Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO jobs(id,model,seconds,size,created_at,kind)
		VALUES ('img_1','nano_banana_pro','','1024x1024',2,'image');
		UPDATE jobs SET status='completed', credits_used=0.5 WHERE id='img_1';`)
	if err != nil {
		t.Fatal(err)
	}
	page, err := repo.Jobs(ctx, Filters{Page: 1, Limit: 5})
	if err != nil || len(page.Items) != 2 {
		t.Fatal(page, err)
	}
	preview, video := page.Items[0], page.Items[1]
	if preview.Kind != "image" || preview.Size != "1024x1024" || preview.CreditsUsed == nil || *preview.CreditsUsed != 0.5 || video.Kind != "video" || video.Seconds != "5" || video.CreditsUsed != nil {
		t.Fatalf("invalid job projections: %+v", page.Items)
	}
	events, err := repo.Events(ctx, Filters{Page: 1, Limit: 5})
	if err != nil || len(events.Items) != 2 || events.Items[0].Event != "job.completed" || events.Items[0].Message != "生成任务已完成" {
		t.Fatalf("unexpected events after upgrading triggers: %+v, %v", events.Items, err)
	}
	for _, e := range events.Items {
		if e.CreditsUsed == nil || *e.CreditsUsed != 0.5 || e.JobStatus != "completed" {
			t.Fatalf("missing related job payment: %+v", e)
		}
	}
	for _, event := range []string{"generation.unlimited_unavailable", "account.added"} {
		if err := repo.Record(ctx, "info", event, event, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	events, err = repo.Events(ctx, Filters{Page: 1, Limit: 2})
	if err != nil || len(events.Items) != 2 || events.Items[0].CreditsUsed != nil || events.Items[1].CreditsUsed == nil || *events.Items[1].CreditsUsed != 0 {
		t.Fatal("unexpected unassociated event payments", events, err)
	}
	if _, err = db.Exec(`INSERT INTO jobs(id,model,seconds,size,created_at,kind,status)
		VALUES ('img_2','nano_banana_pro','','auto',2,'image','completed')`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		kind, state, search, want string
		page, total               int
	}{
		{"image", "completed", "nano", "img_2", 1, 2},
		{"image", "completed", "nano", "img_1", 2, 2},
		{"video", "queued", "", "video_1", 1, 1},
		{"video", "completed", "nano", "", 1, 0},
	} {
		got, err := repo.Jobs(ctx, Filters{Kind: tc.kind, State: tc.state, Account: "a", Search: tc.search, Page: tc.page, Limit: 1})
		if err != nil || got.Total != tc.total {
			t.Fatalf("filtered page %+v = %+v, %v", tc, got, err)
		}
		if tc.want == "" && len(got.Items) != 0 || tc.want != "" && (len(got.Items) != 1 || got.Items[0].ID != tc.want) {
			t.Fatalf("unexpected page %+v = %+v", tc, got)
		}
	}
}

func TestActivityWindowByKind(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`CREATE TABLE jobs (kind TEXT, status TEXT, created_at INTEGER, completed_at INTEGER);
		INSERT INTO jobs VALUES
		('image','completed',913601,913621), ('image','completed',999000,0), ('image','queued',998000,0),
		('video','failed',998000,999000), ('video','in_progress',1000000,0),
		('video','completed',913600,913611), ('video','completed',1000001,1000120)`)
	if err != nil {
		t.Fatal(err)
	}
	repo := Repository{db: db}
	now := time.Unix(1000000, 0)
	day, err := repo.Activity(ctx, "24h", now)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := *day.ByKind["image"], (KindStats{Total: 3, Queued: 1, Completed: 2, TimedCount: 1, ElapsedSeconds: 20}); got != want {
		t.Errorf("image totals = %+v, want %+v", got, want)
	}
	if got, want := *day.ByKind["video"], (KindStats{Total: 2, Failed: 1, Running: 1}); got != want {
		t.Errorf("video totals = %+v, want %+v", got, want)
	}
	if len(day.Series) != 24 || day.Series[0].Time != 913601 || day.Series[0].Image != 1 || day.Series[1].Total != 0 || day.Series[23].Image != 2 || day.Series[23].Video != 2 {
		t.Fatalf("invalid hourly buckets: %+v", day.Series)
	}
	week, err := repo.Activity(ctx, "7d", now)
	if err != nil || len(week.Series) != 7 || week.ByKind["video"].Total != 3 || week.ByKind["video"].ElapsedSeconds != 11 || week.Series[5].Video != 1 {
		t.Fatalf("invalid weekly activity: %+v, %v", week, err)
	}
}
