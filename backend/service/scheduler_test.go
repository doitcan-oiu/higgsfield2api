package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSchedulingPolicyAndAccountChanges(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "jobs.db")
	db, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config{PerAccount: 2, Global: 4, PollSeconds: 10}
	if err := db.InitPolicy(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	ids := []string{"a", "b"}
	p, err := db.Policy(ctx)
	if err != nil {
		t.Fatal(err)
	}
	base := p
	p.PausedAccounts = []string{"a"}
	p.Global = 1
	p, err = db.SavePolicy(ctx, p, ids)
	if err != nil || p.Revision != 2 {
		t.Fatal(p, err)
	}
	if _, err := db.SavePolicy(ctx, base, ids); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("missing revision conflict: %v", err)
	}
	bad := p
	bad.PollPerAccount = 0
	if _, err := db.SavePolicy(ctx, bad, ids); !errors.Is(err, ErrInvalidPolicy) {
		t.Fatalf("bad account accepted: %v", err)
	}
	reserve := func(id string, accountIDs []string) (Job, bool, error) {
		return db.Reserve(ctx, Job{ID: id, OwnerID: "project"}, id, "digest", accountIDs, 50, 50)
	}
	j, _, err := reserve("1", []string{"b"})
	if err != nil || j.AccountID != "b" {
		t.Fatal(j, err)
	}
	if _, _, err := reserve("2", ids); !errors.Is(err, ErrCapacity) {
		t.Fatalf("persisted capacity: %v", err)
	}
	if _, err := db.BeginAccountChange(ctx, "b", time.Minute); !errors.Is(err, ErrAccountBusy) {
		t.Fatalf("unconfirmed create should lock worker: %v", err)
	}
	if err := db.Submitted(ctx, "project", "1", "upstream"); err != nil {
		t.Fatal(err)
	}
	p.PausedAccounts = ids
	p, err = db.SavePolicy(ctx, p, ids)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.dueJob(ctx, "b", nil); err != nil {
		t.Fatalf("pause hid live job: %v", err)
	}
	if _, fresh, err := reserve("1", ids); err != nil || fresh {
		t.Fatalf("paused replay: %t %v", fresh, err)
	}
	if err := db.Update(ctx, "project", "1", JobState{Status: "completed"}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.InitPolicy(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	p, err = db.Policy(ctx)
	if err != nil || p.Revision != 3 || len(p.PausedAccounts) != 0 || p.Global != 1 {
		t.Fatal(p, err)
	}
	p.PausedAccounts = nil
	if _, err := db.SavePolicy(ctx, p, ids); err != nil {
		t.Fatal(err)
	}
	token, err := db.BeginAccountChange(ctx, "b", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.BeginAccountChange(ctx, "b", time.Minute); !errors.Is(err, ErrAccountBusy) {
		t.Fatal(err)
	}
	if err := db.EndAccountChange(ctx, "b", "wrong-token"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := reserve("2", []string{"b"}); !errors.Is(err, ErrCapacity) {
		t.Fatalf("lease bypass: %v", err)
	}
	if err := db.EndAccountChange(ctx, "b", token); err != nil {
		t.Fatal(err)
	}
	if _, fresh, err := reserve("2", []string{"b"}); err != nil || !fresh {
		t.Fatal(fresh, err)
	}
}

// Mock transport exercises the real gateway poller and worker JSON protocol.
// Hold the first batch to measure and verify both in-flight limits exactly.
type loadTransport struct {
	mu                     sync.Mutex
	release                chan struct{}
	ready                  chan struct{}
	count, active, peak    int
	byWorker, peaks, calls map[string]int
}

func (m *loadTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	account := req.Header.Get("X-Worker-ID")
	id := req.URL.Path
	m.mu.Lock()
	m.byWorker[account]++
	m.active++
	m.peak = max(m.peak, m.active)
	m.peaks[account] = max(m.peaks[account], m.byWorker[account])
	m.calls[id]++
	m.count++
	if m.count == 6 {
		close(m.ready)
	}
	m.mu.Unlock()
	defer func() { m.mu.Lock(); m.byWorker[account]--; m.active--; m.mu.Unlock() }()
	select {
	case <-m.release:
	case <-req.Context().Done():
		return nil, req.Context().Err()
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"Status":"completed","ResultURL":"https://assets.example/video.mp4","Progress":100}`)), Header: make(http.Header)}, nil
}

func TestSchedulerLoad(t *testing.T) {
	const jobs = 320
	const writers = 32
	ids := []string{"a", "b", "c", "d"}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db, err := openStore(filepath.Join(t.TempDir(), "load.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := config{Global: jobs, PerAccount: jobs / 4, PollSeconds: 1}
	if err := db.InitPolicy(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	p, err := db.Policy(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p.PollParallelism = 6
	p.PollPerAccount = 2
	if _, err := db.SavePolicy(ctx, p, ids); err != nil {
		t.Fatal(err)
	}
	m := &loadTransport{ready: make(chan struct{}), release: make(chan struct{}), peaks: map[string]int{}, byWorker: map[string]int{}, calls: map[string]int{}}
	g := gateway{cfg: cfg, store: db, workers: map[string]remote{}}
	for _, id := range ids {
		g.workers[id] = remote{account: id, address: "http://mock", client: &http.Client{Transport: m}}
	}

	var submit sync.WaitGroup
	errs := make(chan error, writers)
	start := time.Now()
	for w := range writers {
		submit.Add(1)
		go func() {
			defer submit.Done()
			for i := w; i < jobs; i += writers {
				id := fmt.Sprintf("job-%03d", i)
				j, fresh, err := db.Reserve(ctx, Job{ID: id, OwnerID: "client"}, id, "digest", ids, 1, 1)
				if err != nil || !fresh {
					errs <- fmt.Errorf("reserve %q: fresh=%v, %v", id, fresh, err)
					return
				}
				if err := db.Submitted(ctx, j.OwnerID, id, "up-"+id); err != nil {
					errs <- err
					return
				}
				replay, repeat, err := db.Reserve(ctx, Job{ID: "other-" + id, OwnerID: "client"}, id, "digest", ids, 1, 1)
				if err != nil || repeat || replay.ID != j.ID || replay.AccountID != j.AccountID {
					errs <- fmt.Errorf("bad replay %q: %+v, %v", id, replay, err)
					return
				}
			}
		}()
	}
	submit.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	for _, id := range ids {
		var count int
		if err := db.db.QueryRowContext(ctx, "SELECT active FROM account_load WHERE account_id=?", id).Scan(&count); err != nil || count != jobs/len(ids) {
			t.Fatalf("allocation for %s: %d %v", id, count, err)
		}
	}
	pollCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); g.poll(pollCtx) }()
	defer func() { stop(); <-done }()
	select {
	case <-m.ready:
	case <-ctx.Done():
		t.Fatal("first batch did not reach configured parallelism")
	}
	m.mu.Lock()
	for _, id := range ids {
		if m.byWorker[id] == 0 {
			t.Error("first batch starved", id)
		}
	}
	m.mu.Unlock()
	close(m.release)
	for {
		var active int
		if err := db.db.QueryRowContext(ctx, "SELECT SUM(active) FROM account_load").Scan(&active); err != nil {
			t.Fatal(err)
		}
		if active == 0 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%d jobs still active", active)
		case <-time.After(5 * time.Millisecond):
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.count != jobs || len(m.calls) != jobs || m.peak != 6 {
		t.Fatalf("polls=%d unique=%d max=%d", m.count, len(m.calls), m.peak)
	}
	for _, peak := range m.peaks {
		if peak > 2 {
			t.Fatalf("worker peak %d", peak)
		}
	}
	t.Logf("%d submissions + %d idempotent replays, %d workers x %d jobs, %d unique polls, peak global=%d per worker=%v, elapsed=%s", jobs, jobs, len(ids), jobs/len(ids), m.count, m.peak, m.peaks, time.Since(start).Round(time.Millisecond))
}

func TestSchedulerBackoffSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "db")
	db, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	j, _, err := db.Reserve(ctx, Job{ID: "j", OwnerID: "o"}, "i", "d", []string{"a"}, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Submitted(ctx, "o", "j", "up"); err != nil {
		t.Fatal(err)
	}
	if err := db.scheduleNext(ctx, j, 0, time.Second, &UpstreamError{Status: 429}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, _, err := db.dueJob(ctx, "a", nil); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("premature retry: %v", err)
	}
	var next int64
	var failures int
	if err := db.db.QueryRow("SELECT next_poll_ms,poll_failures FROM jobs WHERE id='j'").Scan(&next, &failures); err != nil || failures != 1 || time.Until(time.UnixMilli(next)) < 28*time.Second {
		t.Fatalf("retry=%v failures=%d err=%v", next, failures, err)
	}
}

func TestAccountCooldownCoversOtherJobsAndSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "jobs.db")
	db, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	seed := func(id, account string) Job {
		t.Helper()
		j, _, err := db.Reserve(ctx, Job{ID: id, OwnerID: "owner"}, id, "digest", []string{account}, 10, 10)
		if err != nil {
			t.Fatal(err)
		}
		j.UpstreamID = "up-" + id
		if err = db.Submitted(ctx, j.OwnerID, j.ID, j.UpstreamID); err != nil {
			t.Fatal(err)
		}
		return j
	}
	rate := seed("first", "a")
	other := seed("second", "a")
	seed("third", "b")
	var calls int
	worker := remote{account: "a", address: "http://mock", client: &http.Client{Transport: mediaTransport(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 429, Body: io.NopCloser(strings.NewReader(`{"Status":429,"Message":"limited"}`))}, nil
	})}}
	g := gateway{store: db, workers: map[string]remote{"a": worker}}
	err = g.refresh(ctx, rate)
	var upstream *UpstreamError
	if !errors.As(err, &upstream) || upstream.Status != 429 {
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
	g.store = db
	var cooling *accountCooldown
	if _, _, err = db.dueJob(ctx, "a", nil); !errors.As(err, &cooling) {
		t.Fatalf("other jobs under same account still polled: %v", err)
	}
	if err = g.refresh(ctx, other); !errors.As(err, &cooling) || calls != 1 {
		t.Fatalf("refresh bypassed cooldown: calls=%d, err=%v", calls, err)
	}
	if _, _, err = db.dueJob(ctx, "b", nil); err != nil {
		t.Fatalf("unrelated worker blocked: %v", err)
	}
	_, _, err = db.Reserve(ctx, Job{ID: "fourth", OwnerID: "fresh-owner"}, "4", "d", []string{"a", "b"}, 10, 10)
	if !errors.As(err, &cooling) || cooling.retrySeconds() < 1 || cooling.retrySeconds() > 30 {
		t.Fatalf("fresh request did not honor assigned account's cooldown: %v", err)
	}
	if _, fresh, err := db.Reserve(ctx, Job{ID: "replay", OwnerID: "owner"}, "second", "digest", []string{"a"}, 10, 10); err != nil || fresh {
		t.Fatalf("key replay during cooldown: %v %v", fresh, err)
	}
	// Emulate the deadline passing without a wall-clock wait.
	if _, err = db.db.Exec("UPDATE account_cooldowns SET until_ms=0 WHERE account_id='a'"); err != nil {
		t.Fatal(err)
	}
	if _, _, err = db.dueJob(ctx, "a", nil); err != nil {
		t.Fatalf("worker did not resume: %v", err)
	}
	j, _, err := db.Reserve(ctx, Job{ID: "fourth", OwnerID: "fresh-owner"}, "4", "d", []string{"a", "b"}, 10, 10)
	if err != nil || j.AccountID != "a" {
		t.Fatalf("request moved to another worker: %v %v", j, err)
	}
}
