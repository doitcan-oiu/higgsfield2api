package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func runtimeFixture(t *testing.T, handler func(*http.Request) (*http.Response, error)) (*gateway, project, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "images.sqlite")
	db, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	g := &gateway{store: db, cfg: config{PerAccount: 1, Global: 1, PollSeconds: 1}, workers: map[string]remote{
		"a": {account: "a", token: "worker-test", address: "http://worker.test", client: &http.Client{Transport: mediaTransport(handler)}},
	}}
	t.Cleanup(func() { g.store.Close() })
	return g, project{ID: "test", Accounts: []string{"a"}}, path
}

func imageTestResponse(body string) *http.Response {
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestImageRuntimeCancellationReplayAndRestart(t *testing.T) {
	submitted, continueSubmit := make(chan struct{}), make(chan struct{})
	var submits, polls atomic.Int32
	g, p, path := runtimeFixture(t, func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("X-Worker-ID") != "a" {
			t.Error("wrong account for image job")
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /internal/images":
			if submits.Add(1) == 1 {
				close(submitted)
			}
			<-continueSubmit
			return imageTestResponse(`{"id":"provider-1"}`), nil
		case "GET /internal/jobs/provider-1":
			polls.Add(1)
			return imageTestResponse(`{"status":"completed","progress":100,"result_url":"https://media.example/image.png"}`), nil
		default:
			t.Errorf("unexpected worker call %s %s", r.Method, r.URL.Path)
			return nil, io.ErrUnexpectedEOF
		}
	})
	data := imageInput{Model: "gpt_image_2", Size: "1024x1024", Prompt: "lake", Quality: "medium"}
	firstCtx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { _, err := g.generateImage(firstCtx, p, data, "same"); first <- err }()
	select {
	case <-submitted:
	case <-time.After(3 * time.Second):
		t.Fatal("did not submit")
	}
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("request did not release after cancel: %v", err)
	}
	if _, _, err := g.store.Reserve(context.Background(), Job{ID: "video_2", OwnerID: p.ID}, "", "hash", p.Accounts, 1, 1); !errors.Is(err, ErrCapacity) {
		t.Fatalf("pending image did not reserve video capacity: %v", err)
	}
	if _, _, err := g.store.Reserve(context.Background(), Job{ID: "video_2", OwnerID: p.ID}, "same", "hash", p.Accounts, 1, 1); !errors.Is(err, ErrConflict) {
		t.Fatalf("cross-endpoint key reuse returned %v", err)
	}
	close(continueSubmit)
	if err := g.store.Close(); err != nil {
		t.Fatal(err)
	}
	var err error
	g.store, err = openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = g.store.RecoverInterrupted(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); g.poll(ctx) }()
	defer func() { stop(); wg.Wait() }()
	const clients = 5
	results := make(chan Job, clients)
	var callers sync.WaitGroup
	for range clients {
		callers.Add(1)
		go func() {
			defer callers.Done()
			j, err := g.generateImage(ctx, p, data, "same")
			if err != nil {
				t.Errorf("replay: %v", err)
			}
			results <- j
		}()
	}
	callers.Wait()
	var id string
	for range clients {
		j := <-results
		if id == "" {
			id = j.ID
		}
		if j.Kind != "image" || j.ID != id || j.Status != "completed" || j.ResultURL != "https://media.example/image.png" {
			t.Fatalf("wrong replay: %+v", j)
		}
	}
	if submits.Load() != 1 || polls.Load() != 1 {
		t.Fatal("unexpected submit/poll counts", submits.Load(), polls.Load())
	}
	if _, err := g.store.Get(ctx, "other-project", id); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("replay crossed project boundary")
	}
}

func TestImageRuntimeTrialFailureStaysOnOriginalAccount(t *testing.T) {
	var calls atomic.Int32
	g, _, _ := runtimeFixture(t, func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		var dispatch imageWorkerInput
		if err := json.NewDecoder(r.Body).Decode(&dispatch); err != nil {
			return nil, err
		}
		if dispatch.ExpectedWorkspace != "ws-a" || !dispatch.TrialOnly || r.Header.Get("X-Worker-ID") != "a" {
			t.Error("did not bind trial/workspace before submission")
		}
		calls.Add(1)
		return nil, io.ErrUnexpectedEOF
	})
	g.registry = &accountRegistry{cache: map[string]readinessCache{
		"a": {info: accountInfo{Status: "ready", WorkspaceID: "ws-a", MCPTrial: true}},
		"b": {info: accountInfo{Status: "ready", WorkspaceID: "ws-b", Plan: "Plus"}},
	}}
	g.workers["b"] = g.workers["a"]
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	p := project{ID: "pool", Accounts: []string{"b", "a"}}
	payload := imageInput{Model: "nano_banana_pro", Prompt: "orchard", Size: "auto", Quality: "auto"}
	for attempt := range 2 {
		j, err := g.generateImage(ctx, p, payload, "one-intent")
		var failure *UpstreamError
		if !errors.As(err, &failure) || !failure.Uncertain || failure.Status != 502 || strings.Contains(strings.ToLower(failure.Message), "higgsfield") {
			t.Fatal("ambiguous image submission did not persist its error", err)
		}
		if attempt == 0 {
			_, err = g.store.db.ExecContext(ctx, "UPDATE jobs SET error=? WHERE id=?", "Submission outcome unknown. Could not reach Higgsfield MCP. Check this account’s Higgsfield history before starting another generation.", j.ID)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if calls.Load() != 1 {
		t.Fatal("generation replayed across accounts")
	}
}

func TestImageMigrationRetainsExistingVideoJobs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.sqlite")
	db, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_, _, err = db.Reserve(ctx, Job{ID: "video_legacy", OwnerID: "studio", Model: "seedance1_5"}, "existing", "old-digest", []string{"a"}, 1, 1)
	if err == nil {
		err = db.Submitted(ctx, "studio", "video_legacy", "upstream-video")
	}
	if err != nil {
		t.Fatal(err)
	}
	// Recreate the pre-image schema while retaining the actual job row and
	// existing owner/idempotency constraint.
	if _, err = db.db.Exec(`DROP TRIGGER media_archive_on_completion;
		DROP TABLE media_archives;
		DROP TABLE media_settings;
		DROP TABLE media_storage_profiles;
		DROP INDEX jobs_missing_payment;
		ALTER TABLE jobs DROP COLUMN image_requested_size;
		ALTER TABLE jobs DROP COLUMN credits_used;
		ALTER TABLE jobs DROP COLUMN credits_check_after;
		ALTER TABLE jobs DROP COLUMN kind;
		ALTER TABLE jobs DROP COLUMN error_http_status;`); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	legacy, err := db.Get(ctx, "studio", "video_legacy")
	if err != nil || legacy.Kind != "video" || legacy.UpstreamID != "upstream-video" || legacy.CreditsUsed != nil {
		t.Fatalf("legacy video lost: %+v %v", legacy, err)
	}
	// Even identical digests never let an image request replay a video.
	_, _, err = db.Reserve(ctx, Job{ID: "img_mismatch", OwnerID: "studio", Kind: "image"}, "existing", "old-digest", nil, 1, 1)
	if !errors.Is(err, ErrConflict) {
		t.Fatal("failed to isolate idempotency across media kinds", err)
	}
}
