package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"higgsfield2api/backend/adminrepo"
)

func TestStoreConcurrentIdempotencyAndOwnership(t *testing.T) {
	ctx := context.Background()
	db, err := openStore(filepath.Join(t.TempDir(), "tasks.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	type outcome struct {
		job   Job
		fresh bool
		err   error
	}
	const count = 10
	out := make(chan outcome, count)
	var workers sync.WaitGroup
	for i := range count {
		workers.Add(1)
		go func() {
			defer workers.Done()
			j := Job{ID: fmt.Sprintf("v-%d", i), OwnerID: "project", AccountID: fmt.Sprintf("worker-%d", i)}
			job, fresh, err := db.Reserve(ctx, j, "user-key", "request-hash", []string{j.AccountID}, 1, 1)
			out <- outcome{job, fresh, err}
		}()
	}
	workers.Wait()
	close(out)
	var stored Job
	created := 0
	for result := range out {
		if result.err != nil {
			t.Fatal(result.err)
		}
		if stored.ID != "" && (stored.ID != result.job.ID || stored.AccountID != result.job.AccountID) {
			t.Fatalf("same request selected different jobs: %+v, %+v", stored, result.job)
		}
		stored = result.job
		if result.fresh {
			created++
		}
	}
	if created != 1 || stored.Status != "queued" {
		t.Fatalf("created %d with status %q", created, stored.Status)
	}
	_, _, err = db.Reserve(ctx, Job{ID: "different", OwnerID: "project"}, "user-key", "another-body", nil, 1, 1)
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("changed request: %v", err)
	}
	if _, err := db.Get(ctx, "other", stored.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("job visibility: %v", err)
	}
	_, fresh, err := db.Reserve(ctx, Job{ID: "other", OwnerID: "other"}, "user-key", "another-body", []string{"other-worker"}, 0, 0)
	if err != nil || !fresh {
		t.Fatalf("independent project: %v, fresh=%v", err, fresh)
	}
	// An absent Idempotency-Key permits independently billed requests.
	for i := range 2 {
		_, fresh, err := db.Reserve(ctx, Job{ID: fmt.Sprintf("unkeyed%d", i), OwnerID: "project"}, "", "same", []string{"worker"}, 0, 0)
		if err != nil || !fresh {
			t.Fatalf("unkeyed create: %v, fresh=%v", err, fresh)
		}
	}
}

func TestStoreReassignUnsubmittedMovesOneReservation(t *testing.T) {
	ctx := t.Context()
	s, err := openStore(filepath.Join(t.TempDir(), "tasks.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := adminrepo.Open(ctx, s.db); err != nil {
		t.Fatal(err)
	}
	j, _, err := s.reserveTiered(ctx, Job{ID: "unique", OwnerID: "pool"}, "key", "body", accountTiers{trial: []string{"trial-a"}}, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	candidates := accountTiers{regular: []string{"paid-a", "paid-b"}}
	if _, err := s.db.Exec(`CREATE TRIGGER reject_fallback BEFORE INSERT ON admin_events WHEN NEW.event='job.trial_fallback'
		BEGIN SELECT RAISE(ABORT,'simulated audit failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.reassignUnsubmitted(ctx, j, candidates, 1, 1); err == nil {
		t.Fatal("expected transfer to roll back when its audit event fails")
	}
	var heldSlots, newSlots int
	if err := s.db.QueryRow(`SELECT (SELECT active FROM account_load WHERE account_id='trial-a'),
		(SELECT count(*) FROM account_load WHERE account_id='paid-a')`).Scan(&heldSlots, &newSlots); err != nil || heldSlots != 1 || newSlots != 0 {
		t.Fatalf("rolled back reservation: old=%d, new=%d, err=%v", heldSlots, newSlots, err)
	}
	if _, err := s.db.Exec("DROP TRIGGER reject_fallback"); err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := s.reassignUnsubmitted(ctx, j, candidates, 1, 1)
			errs <- err
		}()
	}
	first, second := <-errs, <-errs
	if !(first == nil && errors.Is(second, sql.ErrNoRows) || second == nil && errors.Is(first, sql.ErrNoRows)) {
		t.Fatalf("concurrent transfer outcomes: %v, %v", first, second)
	}
	replay, fresh, err := s.Reserve(ctx, Job{ID: "ignored", OwnerID: j.OwnerID}, "key", "body", nil, 1, 1)
	if err != nil || fresh || replay.ID != j.ID || replay.AccountID != "paid-a" || replay.CreditsUsed != nil {
		t.Fatalf("replayed reservation = %+v, fresh=%v, err=%v", replay, fresh, err)
	}
	var src, dst, total int
	if err := s.db.QueryRowContext(ctx, `SELECT (SELECT active FROM account_load WHERE account_id='trial-a'),
		(SELECT active FROM account_load WHERE account_id='paid-a'), SUM(active) FROM account_load`).Scan(&src, &dst, &total); err != nil || src != 0 || dst != 1 || total != 1 {
		t.Fatalf("loads: %d %d %d, err=%v", src, dst, total, err)
	}
	var account, job, msg, rotation string
	if err := s.db.QueryRowContext(ctx, `SELECT account_id, job_id, message FROM admin_events WHERE event='job.trial_fallback'`).Scan(&account, &job, &msg); err != nil || account != j.AccountID || job != j.ID || !strings.Contains(msg, "0 积分") {
		t.Fatalf("fallback audit = %q %q %q, err=%v", account, job, msg, err)
	}
	if err := s.db.QueryRowContext(ctx, "SELECT last_account FROM rotation WHERE owner_id='pool'").Scan(&rotation); err != nil || rotation != replay.AccountID {
		t.Fatalf("rotation=%q, err=%v", rotation, err)
	}
	if err := s.Submitted(ctx, j.OwnerID, j.ID, "accepted"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.reassignUnsubmitted(ctx, replay, candidates, 1, 1); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("moved accepted job: %v", err)
	}
	charge := 1.5
	if err := s.Update(ctx, j.OwnerID, j.ID, JobState{Status: "completed", CreditsUsed: &charge}); err != nil {
		t.Fatal(err)
	}
	done, err := s.Get(ctx, j.OwnerID, j.ID)
	if err != nil || done.CreditsUsed == nil || *done.CreditsUsed != charge {
		t.Fatalf("final payment = %v, err=%v", done.CreditsUsed, err)
	}
}

func TestStoreReassignRespectsAccountLimitsAndAliases(t *testing.T) {
	ctx := t.Context()
	s, err := openStore(filepath.Join(t.TempDir(), "tasks.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.db.Exec(`INSERT INTO account_readiness(id,ready,billing_key) VALUES
		('trial',1,'w1'),('alias',1,'w1'),('busy',1,'w2'),('busy-alias',1,'w2'),('leased',1,'w3'),('unready',0,'w4')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BeginAccountChange(ctx, "leased", time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Reserve(ctx, Job{ID: "other", OwnerID: "pool"}, "", "", []string{"busy"}, 1, 2); err != nil {
		t.Fatal(err)
	}
	j, _, err := s.Reserve(ctx, Job{ID: "transfer", OwnerID: "pool"}, "", "", []string{"trial"}, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	candidates := accountTiers{regular: []string{"trial", "alias", "leased", "unready", "busy", "busy-alias"}, ready: true}
	if _, err := s.reassignUnsubmitted(ctx, j, candidates, 1, 2); !errors.Is(err, ErrCapacity) {
		t.Fatalf("reassigned to ineligible account: %v", err)
	}
	candidates.regular = append(candidates.regular, "cooling", "paid")
	if err := s.coolAccount(ctx, "cooling"); err != nil {
		t.Fatal(err)
	}
	var cooldown *accountCooldown
	if _, err := s.reassignUnsubmitted(ctx, j, candidates, 1, 2); !errors.As(err, &cooldown) {
		t.Fatalf("bypassed destination cooldown: %v", err)
	}
	if err := s.coolAccount(ctx, j.AccountID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.reassignUnsubmitted(ctx, j, accountTiers{regular: []string{"paid"}}, 1, 2); !errors.As(err, &cooldown) {
		t.Fatalf("bypassed source cooldown: %v", err)
	}
	stored, err := s.Get(ctx, j.OwnerID, j.ID)
	if err != nil || stored.AccountID != j.AccountID || stored.Status != "queued" || stored.CreditsUsed != nil {
		t.Fatalf("failed transfer changed job: %+v, err=%v", stored, err)
	}
}

func TestStoreRechecksPaidCandidateManualTrial(t *testing.T) {
	ctx := t.Context()
	s, err := openStore(filepath.Join(t.TempDir(), "tasks.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	tiers := accountTiers{regular: []string{"paid"}, paidNoteBindings: map[string]trialBinding{"paid": {"paid", "workspace", "ultra"}}, ready: true}
	if _, err := s.db.Exec(`INSERT INTO subscription_trial_notes VALUES('paid','workspace','ultra',0)`); err != nil {
		t.Fatal(err)
	}
	j := Job{ID: "transfer", OwnerID: "pool"}
	if _, _, err := s.reserveTiered(ctx, j, "", "", tiers, 1, 1); !errors.Is(err, errNoEligibleAccounts) {
		t.Fatalf("selected newly marked trial for paid billing: %v", err)
	}
	j, _, err = s.Reserve(ctx, j, "", "", []string{"initial"}, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.reassignUnsubmitted(ctx, j, tiers, 1, 1); !errors.Is(err, errNoEligibleAccounts) {
		t.Fatalf("paid transfer ignored manual note: %v", err)
	}
	if _, err := s.db.Exec(`UPDATE subscription_trial_notes SET expires_at=unixepoch()-1`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.reassignUnsubmitted(ctx, j, tiers, 1, 1); !errors.Is(err, errNoEligibleAccounts) {
		t.Fatalf("expired note was treated as a paid subscription: %v", err)
	}
	if _, err := s.db.Exec(`DELETE FROM subscription_trial_notes WHERE account_id='paid'`); err != nil {
		t.Fatal(err)
	}
	moved, err := s.reassignUnsubmitted(ctx, j, tiers, 1, 1)
	if err != nil || moved.AccountID != "paid" {
		t.Fatalf("removed note still blocked transfer: %+v, %v", moved, err)
	}
}

func TestStorePaidTrialNoteProtectsVerifiedAliases(t *testing.T) {
	for _, tc := range []struct {
		name, primaryKey, aliasKey, workspace, plan string
		confirmedPaid, blocked                      bool
	}{
		{"same verified subscription", "key", "key", "workspace", "ultra", false, true},
		{"different billing identity", "other", "key", "workspace", "ultra", false, false},
		{"unverified identities", "", "", "workspace", "ultra", false, false},
		{"different workspace", "key", "key", "other", "ultra", false, false},
		{"different subscription", "key", "key", "workspace", "plus", false, false},
		{"confirmed paid upstream", "key", "key", "workspace", "ultra", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, err := openStore(filepath.Join(t.TempDir(), "tasks.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if _, err := s.db.Exec(`INSERT INTO account_readiness(id,ready,billing_key) VALUES('main',1,?),('alias',1,?)`, tc.primaryKey, tc.aliasKey); err != nil {
				t.Fatal(err)
			}
			tiers := accountTiers{regular: []string{"main"}, ready: true}
			if !tc.confirmedPaid {
				tiers.paidNoteBindings = map[string]trialBinding{"main": {"main", "workspace", "ultra"}}
			}
			if _, err := s.db.Exec(`INSERT INTO subscription_trial_notes VALUES('alias',?,?,unixepoch()-1)`, tc.workspace, tc.plan); err != nil {
				t.Fatal(err)
			}
			j, _, err := s.reserveTiered(ctx, Job{ID: "job", OwnerID: "pool"}, "", "", tiers, 1, 1)
			if tc.blocked {
				if !errors.Is(err, errNoEligibleAccounts) {
					t.Fatalf("paid reservation through marked alias: %v", err)
				}
			} else if err != nil || j.AccountID != "main" {
				t.Fatalf("unrelated note blocked main: %+v, %v", j, err)
			}
		})
	}
}

func TestStoreLegacyPaidCandidateWaitsForVerifiedBinding(t *testing.T) {
	ctx := t.Context()
	s, err := openStore(filepath.Join(t.TempDir(), "tasks.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.db.Exec(`INSERT INTO subscription_trial_notes VALUES('legacy','old-workspace','ultra',1)`); err != nil {
		t.Fatal(err)
	}
	tiers := accountTiers{regular: []string{"legacy"}, paidNoteBindings: map[string]trialBinding{"legacy": {account: "legacy"}}}
	j := Job{ID: "legacy-job", OwnerID: "pinned"}
	if _, _, err := s.reserveTiered(ctx, j, "", "", tiers, 1, 1); !errors.Is(err, errNoEligibleAccounts) {
		t.Fatalf("unverified legacy worker ignored its old note: %v", err)
	}
	tiers.paidNoteBindings["legacy"] = trialBinding{account: "legacy", workspace: "new-workspace", plan: "ultra"}
	result, _, err := s.reserveTiered(ctx, j, "", "", tiers, 1, 1)
	if err != nil || result.AccountID != "legacy" {
		t.Fatalf("verified different workspace blocked by old note: %+v, %v", result, err)
	}
}

func TestStoreRecoveryAndStaleStatus(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "data", "special #?.sqlite")
	db, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"in-flight", "unconfirmed", "rejected"} {
		if _, _, err := db.Reserve(ctx, Job{ID: id, OwnerID: "client"}, id, "digest", []string{"first"}, 0, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Fail(ctx, "client", "rejected", "insufficient credits"); err != nil {
		t.Fatal(err)
	}
	if err := db.Submitted(ctx, "client", "in-flight", "hf-123"); err != nil {
		t.Fatal(err)
	}
	if err := db.Update(ctx, "client", "in-flight", JobState{Status: "in_progress", Progress: 55}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0600 {
		t.Fatalf("database permissions = %v", st.Mode().Perm())
	}
	db, err = openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.RecoverInterrupted(ctx); err != nil {
		t.Fatal(err)
	}
	replay, fresh, err := db.Reserve(ctx, Job{ID: "second", OwnerID: "client"}, "unconfirmed", "digest", []string{"different"}, 0, 0)
	if err != nil || fresh || replay.AccountID != "first" || replay.Status != "failed" || replay.Error == "" {
		t.Fatalf("ambiguous submission replay: %+v, fresh=%v, err=%v", replay, fresh, err)
	}
	j, err := db.Get(ctx, "client", "rejected")
	if err != nil || j.Error != "insufficient credits" {
		t.Fatalf("recorded submission rejection: %+v, %v", j, err)
	}
	if err := db.Update(ctx, "client", "in-flight", JobState{Status: "queued", Progress: 2}); err != nil {
		t.Fatal(err)
	}
	pending, _, err := db.dueJob(ctx, "first", nil)
	if err != nil || pending.ID != "in-flight" || pending.Status != "in_progress" || pending.Progress != 55 || pending.UpstreamID != "hf-123" {
		t.Fatalf("pending: %+v, %v", pending, err)
	}
	for _, state := range []JobState{
		{Status: "completed", ResultURL: "https://example.com/first"},
		{Status: "failed", Error: "stale poll"},
		{Status: "in_progress", Progress: 70},
		{Status: "completed", ResultURL: "https://example.com/refreshed"},
	} {
		if err := db.Update(ctx, "client", "in-flight", state); err != nil {
			t.Fatal(err)
		}
	}
	j, err = db.Get(ctx, "client", "in-flight")
	if err != nil || j.Status != "completed" || j.Progress != 100 || j.CompletedAt == 0 || j.Error != "" || j.ResultURL != "https://example.com/refreshed" {
		t.Fatalf("completed: %+v, %v", j, err)
	}
	pending, _, err = db.dueJob(ctx, "first", nil)
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("pending after completion: %+v, %v", pending, err)
	}
}

func TestStoreRotationCapacityAndRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "tasks.db")
	db, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	pool := []string{"red", "green", "blue"}
	reserve := func(id string, eligible []string, cap int) (Job, error) {
		t.Helper()
		j, _, err := db.Reserve(ctx, Job{ID: id, OwnerID: "owner"}, id, "same", eligible, 1, cap)
		return j, err
	}
	first, err := reserve("first", pool, 2)
	if err != nil || first.AccountID != "red" {
		t.Fatalf("first = %+v, %v", first, err)
	}
	second, err := reserve("second", pool, 2)
	if err != nil || second.AccountID != "green" {
		t.Fatalf("second = %+v, %v", second, err)
	}
	if _, err = reserve("blocked", pool, 2); !errors.Is(err, ErrCapacity) {
		t.Fatalf("global capacity: %v", err)
	}
	if _, err = reserve("blocked", []string{"red", "green"}, 3); !errors.Is(err, ErrCapacity) {
		t.Fatalf("worker capacity: %v", err)
	}
	if err := db.Submitted(ctx, "owner", "second", "green-upstream"); err != nil {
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
	if err := db.RecoverInterrupted(ctx); err != nil {
		t.Fatal(err)
	}
	next, err := reserve("third", pool, 2)
	if err != nil || next.AccountID != "blue" {
		t.Fatalf("resumed rotation = %+v, %v", next, err)
	}
	// A separate owner can use the same worker pool; worker capacity is global.
	other, _, err := db.Reserve(ctx, Job{ID: "other", OwnerID: "second-owner"}, "", "",
		[]string{"green", "blue", "red"}, 1, 3)
	if err != nil || other.AccountID != "red" {
		t.Fatalf("capacity skip = %+v, %v", other, err)
	}
}
