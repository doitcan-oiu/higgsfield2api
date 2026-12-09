package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRuntimeAccountRegistrationActivationAndRestart(t *testing.T) {
	const poolToken = "test-private-runtime-worker-token"
	const admin = "runtime-admin-key-for-protected-endpoints"
	path := filepath.Join(t.TempDir(), "registry.db")
	cfg := config{Global: 3, PerAccount: 3, PollSeconds: 1}
	ctx := context.Background()
	var mu sync.Mutex
	ready := false
	pinnedReady := false
	failDelete := true
	payments := map[string]int{}
	polls := map[string]int{}
	inspections := map[string]int{}
	provisioned := map[string]bool{}
	mock := mediaTransport(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		id := req.Header.Get("X-Worker-ID")
		path := req.URL.Path
		data := any(map[string]any{})
		status := 200
		if req.URL.Host == "pool.test" {
			prefix := "/accounts/" + id
			if req.Header.Get("Authorization") != "Bearer "+poolToken || !strings.HasPrefix(path, prefix) {
				t.Errorf("unexpected dynamic routing %s", path)
			}
			path = strings.TrimPrefix(path, prefix)
		}
		switch {
		case path == "" && req.Method == "DELETE":
			if failDelete {
				failDelete = false
				status = 503
				data = UpstreamError{Status: 503, Message: "Cleanup interrupted"}
			} else {
				delete(provisioned, id)
			}
		case path == "" && req.Method == "PUT":
			provisioned[id] = true
		case path == "/internal/account":
			inspections[id]++
			if ready && strings.HasPrefix(id, "studio-") {
				data = accountInfo{Status: "ready", Plan: "Plus", Email: "User@example.test", WorkspaceID: "ws-1", Workspaces: []workspaceInfo{{ID: "ws-1"}}}
			} else if id == "a" && pinnedReady {
				data = accountInfo{Status: "ready", Plan: "Plus", WorkspaceID: "ws-pinned"}
			} else {
				data = accountInfo{Status: "login_required", Workspaces: []workspaceInfo{}}
			}
		case path == "/internal/jobs" && req.Method == "POST":
			payments[id]++
			data = map[string]string{"id": fmt.Sprintf("remote-%s-%d", id, payments[id])}
		case strings.HasPrefix(path, "/internal/jobs/"):
			polls[id]++
			data = JobState{Status: "completed", ResultURL: "https://media.example/result.mp4", Progress: 100}
		default:
			t.Errorf("unexpected mock request %s %s", req.Method, path)
			status = 500
		}
		raw, _ := json.Marshal(data)
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(string(raw))), Header: make(http.Header)}, nil
	})
	open := func() *gateway {
		t.Helper()
		db, err := openStore(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.InitPolicy(ctx, cfg); err != nil {
			t.Fatal(err)
		}
		g := &gateway{cfg: cfg, store: db, workers: map[string]remote{"a": {account: "a", address: "http://a.test", client: &http.Client{Transport: mock}}}, projects: map[[32]byte]project{
			sha256.Sum256([]byte("pool-key")):   {ID: "pool", Accounts: []string{"a"}},
			sha256.Sum256([]byte("pinned-key")): {ID: "pinned", Accounts: []string{"a"}},
		}}
		if err := g.initRegistry(ctx, "http://pool.test", poolToken); err != nil {
			t.Fatal(err)
		}
		g.registry.client.Transport = mock
		return g
	}
	g := open()
	withoutPool := &gateway{store: g.store, workers: g.workers, registry: g.registry}
	var unavailable *UpstreamError
	if err := withoutPool.register(ctx, "no-project"); !errors.As(err, &unavailable) || unavailable.Status != 409 {
		t.Fatalf("registration without pool project: %v", err)
	}
	h, m, err := buildConsole(g, admin, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// A login marker cannot be separated from the registry row by a crash.
	expires := time.Now().Add(time.Hour).Unix()
	if _, err := g.store.db.Exec("INSERT INTO onboarding_accounts(id,expires_at) VALUES('onboard-test',?)", expires); err != nil {
		t.Fatal(err)
	}
	if err := g.registerOnboarding(ctx, "onboard-test", expires, initialUpstreamProxy{Mode: "global"}); err == nil || g.isManaged("onboard-test") {
		t.Fatalf("published registration despite marker error: %v", err)
	}
	var registered int
	if err := g.store.db.QueryRow("SELECT COUNT(*) FROM managed_accounts WHERE id='onboard-test'").Scan(&registered); err != nil || registered != 0 {
		t.Fatalf("partial registration %d %v", registered, err)
	}
	if _, err := g.store.db.Exec("DELETE FROM onboarding_accounts WHERE id='onboard-test'"); err != nil {
		t.Fatal(err)
	}
	if err := g.registerOnboarding(ctx, "onboard-test", expires, initialUpstreamProxy{Mode: "global"}); err != nil {
		t.Fatal(err)
	}
	var recordedExpiry int64
	if err := g.store.db.QueryRow("SELECT expires_at FROM onboarding_accounts WHERE id='onboard-test'").Scan(&recordedExpiry); err != nil || recordedExpiry != expires {
		t.Fatal(recordedExpiry, err)
	}
	pollCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); g.poll(pollCtx) }()
	stop := sync.OnceFunc(func() { cancel(); <-done; m.Close(); g.store.Close() })
	defer stop()
	var cookie *http.Cookie
	call := func(method, path, body, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://local.test"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if cookie != nil {
			req.AddCookie(cookie)
		}
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	if w := call("POST", "/admin/api/accounts", `{"id":"no-auth"}`, ""); w.Code != 401 {
		t.Fatal(w.Code)
	}
	w := call("POST", "/admin/api/session", `{"key":"`+admin+`"}`, "")
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	cookie = w.Result().Cookies()[0]
	for _, input := range []struct {
		body   string
		status int
	}{
		{`{"id":"../escape"}`, 400}, {`{"id":"good","url":"http://elsewhere"}`, 400}, {`{"id":"a"}`, 409},
	} {
		if w := call("POST", "/admin/api/accounts", input.body, ""); w.Code != input.status {
			t.Fatalf("input %s: %d %s", input.body, w.Code, w.Body.String())
		}
	}
	const requests = 12
	results := make(chan int, requests)
	for range requests {
		go func() { results <- call("POST", "/admin/api/accounts", `{"id":"studio-c"}`, "").Code }()
	}
	created := 0
	for range requests {
		switch code := <-results; code {
		case 201:
			created++
		case 409:
		default:
			t.Fatalf("register: %d", code)
		}
	}
	if created != 1 {
		t.Fatalf("%d registrations", created)
	}
	if w := call("POST", "/v1/videos", `{"prompt":"no candidates"}`, "pool-key"); w.Code != 503 || !strings.Contains(w.Body.String(), "no_ready_accounts") {
		t.Fatal(w.Code, w.Body.String())
	}
	mu.Lock()
	ready = true
	mu.Unlock()
	if info, err := g.refreshReadiness(ctx, "studio-c"); err != nil || info.Status != "ready" {
		t.Fatal(info, err)
	}
	labelPath := "/admin/api/accounts/studio-c/subscription-trial"
	if w := call("PUT", labelPath, `{"workspace_id":"other","plan":"Plus","active":true}`, ""); w.Code != 409 {
		t.Fatalf("accepted a stale subscription label: %d", w.Code)
	}
	if w := call("PUT", labelPath, `{"workspace_id":"ws-1","plan":"Plus","active":true}`, ""); w.Code != 200 {
		t.Fatalf("setting trial label: %d %s", w.Code, w.Body.String())
	}
	for _, path := range []string{"/admin/api/accounts", "/admin/api/accounts/studio-c"} {
		w := call("GET", path, "", "")
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"subscription_trial_source":"manual"`) || !strings.Contains(w.Body.String(), `"subscription_trial":true`) {
			t.Fatalf("missing manual label on %s: %d %s", path, w.Code, w.Body.String())
		}
	}
	if g.cachedReadiness("studio-c").MCPTrial {
		t.Fatal("manual subscription label granted MCP generation entitlement")
	}
	w = call("POST", "/v1/videos", `{"prompt":"mock"}`, "pool-key")
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	id := strings.TrimPrefix(w.Header().Get("Location"), "/v1/videos/")
	until := time.Now().Add(4 * time.Second)
	for {
		j, err := g.store.Get(ctx, "pool", id)
		if err != nil || j.AccountID != "studio-c" {
			t.Fatal(j, err)
		}
		if j.Status == "completed" {
			break
		}
		if time.Now().After(until) {
			t.Fatal("live poller never discovered registered worker")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := g.refreshReadiness(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if w = call("POST", "/v1/videos", `{"prompt":"pinned"}`, "pinned-key"); w.Code != 503 {
		t.Fatalf("pinned project selected a different account while its own needed login: %d", w.Code)
	}
	mu.Lock()
	pinnedReady = true
	mu.Unlock()
	if _, err := g.refreshReadiness(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if w = call("POST", "/v1/videos", `{"prompt":"pinned"}`, "pinned-key"); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if _, err := g.store.db.Exec("UPDATE scheduling SET paused=?", `["studio-c"]`); err != nil {
		t.Fatal(err)
	}
	stop()
	restored := open()
	if p, err := restored.store.Policy(ctx); err != nil || len(p.PausedAccounts) != 0 {
		t.Fatalf("legacy pause survived migration: %+v %v", p, err)
	}
	if ids, err := restored.poolAccounts(ctx, project{ID: "pool", Accounts: []string{"a"}}); err != nil || len(ids) != 0 {
		t.Fatalf("trusted readiness from before restart: %v %v", ids, err)
	}
	if _, err := restored.refreshReadiness(ctx, "studio-c"); err != nil {
		t.Fatal(err)
	}
	if err := restored.register(ctx, "studio-d"); err != nil {
		t.Fatal(err)
	}
	if _, err := restored.refreshReadiness(ctx, "studio-d"); err != nil {
		t.Fatal(err)
	}
	ids, err := restored.poolAccounts(ctx, project{ID: "pool", Accounts: []string{"a"}})
	if err != nil || !slices.Equal(ids, []string{"studio-c"}) {
		t.Fatalf("duplicates were both eligible %v %v", ids, err)
	}
	// Both registered IDs share a verified billing identity. Even with a
	// stale caller's list, a second alias cannot consume a second slot.
	pol, err := restored.store.Policy(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pol.PerAccount = 1
	if _, err := restored.store.SavePolicy(ctx, pol, restored.accountIDs()); err != nil {
		t.Fatal(err)
	}
	job, _, err := restored.store.Reserve(ctx, Job{ID: "virtual-slot", OwnerID: "pool"}, "slot", "digest", []string{"studio-c"}, 1, 8)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := restored.store.Reserve(ctx, Job{ID: "extra-slot", OwnerID: "pool"}, "extra", "digest", []string{"studio-d"}, 1, 8); !errors.Is(err, ErrCapacity) {
		t.Fatalf("billing identity capacity bypass: %v", err)
	}
	if err := restored.deleteAccount(ctx, "studio-c"); !errors.Is(err, ErrAccountBusy) {
		t.Fatalf("deletion while submitting: %v", err)
	}
	if err := restored.store.Fail(ctx, "pool", job.ID, "mock rejected"); err != nil {
		t.Fatal(err)
	}
	lease, err := restored.store.BeginAccountChange(ctx, "studio-c", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	before := inspections["studio-c"]
	mu.Unlock()
	if v, err := restored.refreshReadiness(ctx, "studio-c"); err != nil || v.Status != "unknown" {
		t.Fatalf("lease still appears ready: %+v %v", v, err)
	}
	if !restored.registry.cache["studio-c"].next.After(time.Now().Add(30 * time.Second)) {
		t.Fatal("lease would monopolize the background probe queue")
	}
	mu.Lock()
	after := inspections["studio-c"]
	mu.Unlock()
	if after != before {
		t.Fatal("contacted the worker during an active credential change")
	}
	if err := restored.deleteAccount(ctx, "studio-c"); !errors.Is(err, ErrAccountBusy) {
		t.Fatalf("deletion while authorizing: %v", err)
	}
	if err := restored.store.EndAccountChange(ctx, "studio-c", lease); err != nil {
		t.Fatal(err)
	}
	if v, err := restored.refreshReadiness(ctx, "studio-c"); err != nil || v.Status != "ready" {
		t.Fatalf("post-login event could not refresh before scheduled probe: %+v %v", v, err)
	}
	if err := restored.deleteAccount(ctx, "a"); !errors.As(err, &unavailable) || unavailable.Status != 409 {
		t.Fatalf("deleted static worker: %v", err)
	}
	temporaryProxy := "http://test:ephemeral@proxy.test:8080"
	if _, err := restored.store.saveUpstreamProxy(ctx, "studio-c", "private", &temporaryProxy, 0); err != nil {
		t.Fatal(err)
	}
	if err := restored.deleteAccount(ctx, "studio-c"); !errors.As(err, &unavailable) || unavailable.Status != 503 {
		t.Fatalf("did not preserve upstream failure: %v", err)
	}
	if restored.cachedReadiness("studio-c").Status != "deleting" {
		t.Fatal("deleting worker still available")
	}
	if _, _, err := restored.store.Reserve(ctx, Job{ID: "stale", OwnerID: "owner"}, "stale", "d", []string{"studio-c"}, 1, 8); err == nil {
		t.Fatal("stale reservation during deletion")
	}
	if _, err := restored.store.BeginAccountChange(ctx, "studio-c", time.Minute); !errors.Is(err, ErrAccountBusy) {
		t.Fatalf("reauthorized deleting identity: %v", err)
	}
	restored.store.Close()
	recovered := open()
	defer recovered.store.Close()
	cleanupCtx, end := context.WithCancel(ctx)
	doneCleanup := make(chan struct{})
	go func() { defer close(doneCleanup); recovered.resumeDeletions(cleanupCtx) }()
	deadline := time.Now().Add(3 * time.Second)
	for recovered.isManaged("studio-c") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	end()
	<-doneCleanup
	if recovered.isManaged("studio-c") {
		t.Fatal("unfinished deletion not recovered")
	}
	if proxy, err := readUpstreamProxy(ctx, recovered.store.db, "studio-c"); err != nil || proxy.URL != "" || proxy.Revision != 0 {
		t.Fatal("deleted worker retained its private proxy")
	}
	if err := recovered.deleteAccount(ctx, "studio-c"); err != nil {
		t.Fatal("repeat DELETE", err)
	}
	if err := recovered.register(ctx, "studio-c"); !errors.Is(err, errAccountExists) {
		t.Fatalf("reused tombstone: %v", err)
	}
	if j, err := recovered.store.Get(ctx, "pool", id); err != nil || j.AccountID != "studio-c" || j.Status != "completed" {
		t.Fatal("job history lost", j, err)
	}
	if j, fresh, err := recovered.store.Reserve(ctx, Job{ID: "replay", OwnerID: "pool"}, "slot", "digest", nil, 1, 8); err != nil || fresh || j.ID != "virtual-slot" {
		t.Fatalf("lost historical idempotency %+v %v %v", j, fresh, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if payments["studio-c"] != 1 || payments["a"] != 1 || polls["studio-c"] != 1 || provisioned["studio-c"] {
		t.Fatal(payments, polls, provisioned)
	}
}

func TestDeleteReservationAndCredentialChangeAreMutuallyExclusive(t *testing.T) {
	db, err := openStore(filepath.Join(t.TempDir(), "barrier.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	cfg := config{PerAccount: 1, Global: 100, PollSeconds: 1}
	if err := db.InitPolicy(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	g := gateway{store: db, projects: map[[32]byte]project{sha256.Sum256([]byte("test-project")): {ID: "pool", Accounts: []string{"a"}}}}
	if err := g.initRegistry(ctx, "http://pool.test", "test-private-runtime-worker-token"); err != nil {
		t.Fatal(err)
	}
	g.registry.client.Transport = mediaTransport(func(r *http.Request) (*http.Response, error) {
		data := "{}"
		if r.Method == "GET" {
			data = `{"status":"ready","workspace_id":"ws","email":"u@example.test"}`
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(data))}, nil
	})
	for i := range 12 {
		id := fmt.Sprintf("account-%d", i)
		if err := g.register(ctx, id); err != nil {
			t.Fatal(err)
		}
		if _, err := g.refreshReadiness(ctx, id); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		var group sync.WaitGroup
		var deletion, change, reservation error
		var lease string
		group.Go(func() { <-start; deletion = g.deleteAccount(ctx, id) })
		group.Go(func() { <-start; lease, change = db.BeginAccountChange(ctx, id, time.Minute) })
		group.Go(func() {
			<-start
			_, _, reservation = db.Reserve(ctx, Job{ID: "job-" + id, OwnerID: "pool"}, "", "", []string{id}, 1, 100)
		})
		close(start)
		group.Wait()
		var wins int
		for _, result := range []error{deletion, change, reservation} {
			if result == nil {
				wins++
			}
		}
		if wins != 1 {
			t.Fatalf("expected one owner: deletion %v, change %v, reservation %v", deletion, change, reservation)
		}
		if reservation == nil {
			if err := db.Fail(ctx, "pool", "job-"+id, "mock finished"); err != nil {
				t.Fatal(err)
			}
		}
		if change == nil {
			if err := db.EndAccountChange(ctx, id, lease); err != nil {
				t.Fatal(err)
			}
		}
	}
}
