package service

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

var (
	ErrRevisionConflict = errors.New("scheduling settings have changed")
	ErrInvalidPolicy    = errors.New("invalid scheduling settings")
	ErrAccountBusy      = errors.New("account has an active job or credential change")
)

type SchedulingPolicy struct {
	Revision        int64    `json:"revision"`
	PerAccount      int      `json:"max_active_per_account"`
	Global          int      `json:"max_active_total"`
	PollSeconds     int      `json:"poll_seconds"`
	PollParallelism int      `json:"poll_parallelism"`
	PollPerAccount  int      `json:"poll_per_account"`
	PausedAccounts  []string `json:"paused_accounts"`
}

func (s *Store) migrateScheduling() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Older deployments contained only video jobs. Their new kind must be
	// available to all readers before polling resumes or the dashboard opens.
	for column, definition := range map[string]string{
		"next_poll_ms":        "INTEGER NOT NULL DEFAULT 0",
		"poll_failures":       "INTEGER NOT NULL DEFAULT 0",
		"kind":                "TEXT NOT NULL DEFAULT 'video' CHECK(kind IN ('video','image'))",
		"error_http_status":   "INTEGER NOT NULL DEFAULT 0",
		"credits_used":        "REAL CHECK(credits_used >= 0)",
		"credits_check_after": "INTEGER NOT NULL DEFAULT 0",
		// Legacy prompt_tokens also counted reference images. Leave the text
		// count NULL for those rows, as the original prompts were not stored.
		"text_prompt_tokens":   "INTEGER CHECK(text_prompt_tokens >= 0)",
		"is_draft":             "INTEGER NOT NULL DEFAULT 0",
		"job_workspace_id":     "TEXT NOT NULL DEFAULT ''",
		"mime_type":            "TEXT NOT NULL DEFAULT ''",
		"image_requested_size": "TEXT NOT NULL DEFAULT ''",
	} {
		var count int
		if err := tx.QueryRow("SELECT count(*) FROM pragma_table_info('jobs') WHERE name=?", column).Scan(&count); err != nil {
			return err
		}
		if count == 0 {
			if _, err := tx.Exec("ALTER TABLE jobs ADD COLUMN " + column + " " + definition); err != nil {
				return err
			}
		}
	}
	_, err = tx.Exec(`
		CREATE TABLE IF NOT EXISTS managed_accounts(id TEXT PRIMARY KEY NOT NULL, created_at INTEGER NOT NULL);
		CREATE INDEX IF NOT EXISTS jobs_due ON jobs(account_id, next_poll_ms, created_at, id)
			WHERE status IN ('queued','in_progress') AND upstream_id <> '';
		CREATE INDEX IF NOT EXISTS jobs_missing_payment ON jobs(credits_check_after, created_at DESC, id)
			WHERE credits_used IS NULL AND upstream_id<>'' AND status IN ('completed','failed');
		CREATE TABLE IF NOT EXISTS account_changes(
			account_id TEXT PRIMARY KEY, token TEXT NOT NULL, expires_at INTEGER NOT NULL
		);
		CREATE TABLE IF NOT EXISTS account_cooldowns(
			account_id TEXT PRIMARY KEY, until_ms INTEGER NOT NULL
		);
		CREATE TABLE IF NOT EXISTS scheduling(
			id INTEGER PRIMARY KEY CHECK (id = 1), revision INTEGER NOT NULL,
			per_account INTEGER NOT NULL, global_limit INTEGER NOT NULL, poll_seconds INTEGER NOT NULL,
			poll_parallel INTEGER NOT NULL, poll_account INTEGER NOT NULL, paused TEXT NOT NULL
		);
		CREATE TABLE IF NOT EXISTS account_load(account_id TEXT PRIMARY KEY, active INTEGER NOT NULL CHECK(active >= 0));
		DELETE FROM account_load;
		INSERT INTO account_load SELECT account_id, COUNT(*) FROM jobs
			WHERE status IN ('queued','in_progress') GROUP BY account_id;
		CREATE TRIGGER IF NOT EXISTS job_reserved AFTER INSERT ON jobs
		WHEN NEW.status IN ('queued','in_progress')
		BEGIN
			INSERT INTO account_load VALUES(NEW.account_id,1)
				ON CONFLICT(account_id) DO UPDATE SET active=active+1;
		END;
		CREATE TRIGGER IF NOT EXISTS job_finished AFTER UPDATE OF status ON jobs
		WHEN OLD.status IN ('queued','in_progress') AND NEW.status IN ('completed','failed')
		BEGIN UPDATE account_load SET active=active-1 WHERE account_id=OLD.account_id; END;
		CREATE TRIGGER IF NOT EXISTS job_reassigned AFTER UPDATE OF account_id ON jobs
		WHEN OLD.account_id<>NEW.account_id AND OLD.status='queued' AND NEW.status='queued'
		BEGIN
			UPDATE account_load SET active=active-1 WHERE account_id=OLD.account_id;
			INSERT INTO account_load VALUES(NEW.account_id,1)
				ON CONFLICT(account_id) DO UPDATE SET active=active+1;
		END;
	`)
	if err != nil {
		return err
	}
	var column int
	if err := tx.QueryRow("SELECT count(*) FROM pragma_table_info('managed_accounts') WHERE name='state'").Scan(&column); err != nil {
		return err
	}
	if column == 0 {
		if _, err = tx.Exec("ALTER TABLE managed_accounts ADD COLUMN state TEXT NOT NULL DEFAULT 'active' CHECK(state IN ('active','deleting','deleted'))"); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(`CREATE TABLE IF NOT EXISTS account_readiness(id TEXT PRIMARY KEY, ready INTEGER NOT NULL DEFAULT 0, epoch INTEGER NOT NULL DEFAULT 0,billing_key TEXT NOT NULL DEFAULT '');
		CREATE INDEX IF NOT EXISTS account_readiness_billing ON account_readiness(billing_key) WHERE billing_key<>'';
		UPDATE scheduling SET paused='[]', revision=revision+1 WHERE paused<>'[]';`); err != nil {
		return err
	}
	return tx.Commit()
}

func defaultPolicy(c config) SchedulingPolicy {
	return SchedulingPolicy{Revision: 1, PerAccount: c.PerAccount, Global: c.Global,
		PollSeconds: c.PollSeconds, PollParallelism: 8, PollPerAccount: 2, PausedAccounts: []string{}}
}

func (p SchedulingPolicy) validate(ids []string) error {
	for _, b := range []struct {
		name       string
		value, max int
	}{
		{"max_active_per_account", p.PerAccount, 1024}, {"max_active_total", p.Global, 10000},
		{"poll_seconds", p.PollSeconds, 3600}, {"poll_parallelism", p.PollParallelism, 128}, {"poll_per_account", p.PollPerAccount, 64},
	} {
		if b.value < 1 || b.value > b.max {
			return fmt.Errorf("%w: %s must be between 1 and %d", ErrInvalidPolicy, b.name, b.max)
		}
	}
	return nil
}

// Seed only on first start. Operator changes survive restarts and config reloads.
func (s *Store) InitPolicy(ctx context.Context, c config) error {
	p := defaultPolicy(c)
	if err := p.validate(nil); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO scheduling VALUES(1,1,?,?,?,?,?,'[]') ON CONFLICT DO NOTHING`,
		p.PerAccount, p.Global, p.PollSeconds, p.PollParallelism, p.PollPerAccount)
	return err
}

type policyReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readPolicy(ctx context.Context, q policyReader) (SchedulingPolicy, error) {
	var p SchedulingPolicy
	var paused string
	err := q.QueryRowContext(ctx, `SELECT revision,per_account,global_limit,poll_seconds,poll_parallel,poll_account,paused
		FROM scheduling WHERE id=1`).Scan(&p.Revision, &p.PerAccount, &p.Global, &p.PollSeconds, &p.PollParallelism, &p.PollPerAccount, &paused)
	if err == nil {
		err = json.Unmarshal([]byte(paused), &p.PausedAccounts)
	}
	return p, err
}
func (s *Store) Policy(ctx context.Context) (SchedulingPolicy, error) { return readPolicy(ctx, s.db) }

func (s *Store) SavePolicy(ctx context.Context, p SchedulingPolicy, ids []string) (SchedulingPolicy, error) {
	p.PausedAccounts = []string{}
	if err := p.validate(ids); err != nil {
		return p, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return p, err
	}
	defer tx.Rollback()
	old, err := readPolicy(ctx, tx)
	if err != nil {
		return p, err
	}
	if old.Revision != p.Revision {
		return p, ErrRevisionConflict
	}
	err = tx.QueryRowContext(ctx, `UPDATE scheduling SET revision=revision+1,per_account=?,global_limit=?,
		poll_seconds=?,poll_parallel=?,poll_account=?,paused='[]' WHERE id=1 AND revision=? RETURNING revision`,
		p.PerAccount, p.Global, p.PollSeconds, p.PollParallelism, p.PollPerAccount, p.Revision).Scan(&p.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrRevisionConflict
	}
	if err != nil {
		return p, err
	}
	if p.PollSeconds < old.PollSeconds {
		deadline := time.Now().Add(time.Duration(p.PollSeconds) * time.Second).UnixMilli()
		_, err = tx.ExecContext(ctx, `UPDATE jobs SET next_poll_ms=?
		WHERE status IN ('queued','in_progress') AND upstream_id<>'' AND poll_failures=0 AND next_poll_ms>?`, deadline, deadline)
		if err != nil {
			return p, err
		}
	}
	if err := tx.Commit(); err != nil {
		return p, err
	}
	signalScheduler(s.policyChanged)
	return p, nil
}

// Lease acquisition shares the SQLite write lock with new task reservations.
// A token-bound release cannot clear another administrator's later lease.
func (s *Store) BeginAccountChange(ctx context.Context, id string, ttl time.Duration) (string, error) {
	if ttl <= 0 {
		return "", errors.New("invalid account change timeout")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var retired bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM managed_accounts WHERE id=? AND state!='active')", id).Scan(&retired); err != nil {
		return "", err
	}
	if retired {
		return "", ErrAccountBusy
	}
	var active bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM account_load WHERE account_id=? AND active>0)", id).Scan(&active); err != nil {
		return "", err
	}
	if active {
		return "", ErrAccountBusy
	}
	token := rand.Text()
	now := time.Now()
	result, err := tx.ExecContext(ctx, `INSERT INTO account_changes(account_id,token,expires_at) VALUES(?,?,?)
		ON CONFLICT(account_id) DO UPDATE SET token=excluded.token,expires_at=excluded.expires_at WHERE expires_at<=?`,
		id, token, now.Add(ttl).UnixMilli(), now.UnixMilli())
	if err != nil {
		return "", err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return "", err
	}
	if n == 0 {
		return "", ErrAccountBusy
	}
	if _, err = tx.ExecContext(ctx, "UPDATE account_readiness SET ready=0,epoch=epoch+1 WHERE id=?", id); err != nil {
		return "", err
	}
	if err = tx.Commit(); err != nil {
		return "", err
	}
	return token, nil
}

func (s *Store) EndAccountChange(ctx context.Context, id, token string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM account_changes WHERE account_id=? AND token=?", id, token)
	return err
}

// When upstream throttles an account, use the same minimum
// delay exposed to clients, and share it across status checks and submissions.
const accountCooldownDuration = 30 * time.Second

type accountCooldown struct{ until time.Time }

func (e *accountCooldown) Error() string { return "Higgsfield rate-limited this account. Retry later." }
func (e *accountCooldown) retrySeconds() int {
	return max(1, int((time.Until(e.until)+time.Second-1)/time.Second))
}

func checkCooldown(ctx context.Context, q policyReader, account string) error {
	var until int64
	err := q.QueryRowContext(ctx, "SELECT until_ms FROM account_cooldowns WHERE account_id=? AND until_ms>?", account, time.Now().UnixMilli()).Scan(&until)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return &accountCooldown{time.UnixMilli(until)}
}

func (s *Store) coolAccount(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO account_cooldowns(account_id,until_ms) VALUES(?,?)
		ON CONFLICT(account_id) DO UPDATE SET until_ms=MAX(until_ms,excluded.until_ms)`, id, time.Now().Add(accountCooldownDuration).UnixMilli())
	return err
}

func signalScheduler(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}
