package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"higgsfield2api/backend/internal/workerlogin"
)

func deletionConsole(t *testing.T, removed func(*gateway, string)) (*console, *atomic.Int32) {
	t.Helper()
	ctx := context.Background()
	db, err := openStore(filepath.Join(t.TempDir(), "deletion.db"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config{PerAccount: 1, Global: 8, PollSeconds: 1}
	if err := db.InitPolicy(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec("CREATE TABLE onboarding_accounts(id TEXT PRIMARY KEY, expires_at INTEGER NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	g := &gateway{store: db, cfg: cfg, projects: map[[32]byte]project{sha256.Sum256([]byte("deletion-test-project")): {ID: "pool"}}}
	if err := g.initRegistry(ctx, "http://pool.test", "test-deletion-worker-private-key"); err != nil {
		t.Fatal(err)
	}
	deletions := new(atomic.Int32)
	g.registry.client.Transport = mediaTransport(func(r *http.Request) (*http.Response, error) {
		id := r.Header.Get("X-Worker-ID")
		path := strings.TrimPrefix(r.URL.Path, "/accounts/"+id)
		body := "{}"
		switch r.Method + " " + path {
		case "GET /internal/account":
			body = `{"status":"ready","workspace_id":"ws","email":"fixture@example.test"}`
		case "POST /internal/account/login", "GET /internal/account/login":
			q := url.Values{"response_type": {"code"}, "client_id": {"fixture"}, "prompt": {"login"}, "max_age": {"0"}, "state": {"fixture-state-" + id}, "code_challenge": {"fixture-challenge"}, "code_challenge_method": {"S256"}, "redirect_uri": {workerlogin.CallbackURL}}
			data, _ := json.Marshal(loginInfo{Status: "awaiting_authorization", AuthorizeURL: mcpAuthorizeURL + "?" + q.Encode(), ExpiresAt: time.Now().Add(workerlogin.Lifetime).Unix()})
			body = string(data)
		case "DELETE ":
			deletions.Add(1)
			if removed != nil {
				removed(g, id)
			}
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	m := newAccountManager(g.worker, db)
	t.Cleanup(func() { m.Close(); db.Close() })
	return &console{g: g, accounts: m}, deletions
}

func TestExplicitAccountDeletionClearsOrphanedChange(t *testing.T) {
	ctx := context.Background()
	c, deletions := deletionConsole(t, func(g *gateway, id string) {
		var state string
		var leases int
		if err := g.store.db.QueryRow("SELECT state FROM managed_accounts WHERE id=?", id).Scan(&state); err != nil || state != "deleting" {
			t.Fatal("pool removal was not fenced", state, err)
		}
		if err := g.store.db.QueryRow("SELECT count(*) FROM account_changes WHERE account_id=?", id).Scan(&leases); err != nil || leases != 0 {
			t.Fatal("lease still present during removal", leases, err)
		}
		if _, err := g.store.BeginAccountChange(ctx, id, time.Minute); !errors.Is(err, ErrAccountBusy) {
			t.Fatal("new change entered after deletion fence", err)
		}
		if _, _, err := g.store.Reserve(ctx, Job{ID: "late-job", OwnerID: "pool"}, "", "", []string{id}, 1, 8); err == nil {
			t.Fatal("new generation entered after deletion fence")
		}
	})
	const id = "orphaned-login"
	if err := c.g.register(ctx, id); err != nil {
		t.Fatal(err)
	}
	// The store retains this lease after a gateway restart, with no watcher in
	// the new account manager to release it or cancel the old login.
	lease, err := c.g.store.BeginAccountChange(ctx, id, 12*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.g.deleteAccount(ctx, id); !errors.Is(err, ErrAccountBusy) || deletions.Load() != 0 {
		t.Fatal("automatic cleanup bypassed active lease", err)
	}
	if err := c.removeAccount(ctx, id); err != nil || c.g.isManaged(id) || deletions.Load() != 1 {
		t.Fatal("explicit removal did not retire leased account", err)
	}
	if err := c.g.store.EndAccountChange(ctx, id, lease); err != nil {
		t.Fatal("late lease owner could not finish harmlessly", err)
	}
	if _, err := c.g.store.BeginAccountChange(ctx, id, time.Minute); !errors.Is(err, ErrAccountBusy) {
		t.Fatal("retired account accepted a new change", err)
	}
}

func TestExplicitAccountDeletionKeepsActiveJobs(t *testing.T) {
	ctx := context.Background()
	c, deletions := deletionConsole(t, nil)
	const id = "generating-account"
	if err := c.g.register(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := c.g.refreshReadiness(ctx, id); err != nil {
		t.Fatal(err)
	}
	job, _, err := c.g.store.Reserve(ctx, Job{ID: "active-job", OwnerID: "pool"}, "", "", []string{id}, 1, 8)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	c.onboardingRoutes(mux)
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/admin/api/accounts/"+id, nil))
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "account_busy") || strings.Contains(response.Body.String(), "工作区") || deletions.Load() != 0 {
		t.Fatal("active generation was not protected", response.Code, response.Body.String())
	}
	if stored, err := c.g.store.Get(ctx, "pool", job.ID); err != nil || stored.Status != "queued" || !c.g.isManaged(id) {
		t.Fatal("rejected deletion changed active work", stored, err)
	}
}

func TestExplicitAccountDeletionStopsLoginWatcher(t *testing.T) {
	ctx := context.Background()
	c, _ := deletionConsole(t, nil)
	const id = "pending-login"
	if err := c.g.register(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := c.accounts.StartLogin(ctx, id); err != nil {
		t.Fatal(err)
	}
	c.accounts.mu.Lock()
	done := c.accounts.running[id]
	c.accounts.mu.Unlock()
	if done == nil {
		t.Fatal("login watcher did not start")
	}
	if err := c.removeAccount(ctx, id); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("deleted login watcher waited for the original lease timeout")
	}
	c.accounts.mu.Lock()
	defer c.accounts.mu.Unlock()
	if len(c.accounts.routes) != 0 || c.accounts.running[id] != nil {
		t.Fatal("deleted account retained its callback route or watcher")
	}
}
