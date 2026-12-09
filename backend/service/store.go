package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

var ErrConflict = errors.New("idempotency key already used for a different request")
var ErrCapacity = errors.New("generation capacity is full")
var errNoEligibleAccounts = errors.New("no eligible account for this generation request")

type accountTiers struct {
	trial, regular   []string
	trialExpiry      map[string]int64
	trialPlan        map[string]string
	paidNoteBindings map[string]trialBinding
	workspace        map[string]string
	ready            bool
}

type Job struct {
	ID, OwnerID, AccountID string
	Kind                   string
	ErrorHTTPStatus        int
	Model, Seconds, Size   string
	ImageRequestedSize     string
	Status, UpstreamID     string
	ResultURL, Error       string
	MIMEType               string
	Progress               int
	CreatedAt, CompletedAt int64
	CreditsUsed            *float64
	PromptTokens           *int64
	IsDraft                bool
	WorkspaceID            string
}

type Store struct {
	mediaRoot     string
	archiveWake   chan struct{}
	db            *sql.DB
	newPoll       chan struct{}
	policyChanged chan struct{}
	submitters    sync.WaitGroup
	lifecycleMu   sync.Mutex
	closing       bool
	waitMu        sync.Mutex
	waiting       map[string]*jobWaiter
}

func openStore(path string) (*Store, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0700); err != nil {
		return nil, err
	}
	// SQLite derives journal permissions from the database file.
	f, err := os.OpenFile(abs, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	chmodErr := f.Chmod(0600)
	if err := f.Close(); err != nil {
		return nil, err
	}
	if chmodErr != nil {
		return nil, chmodErr
	}
	dsn := url.URL{Scheme: "file", Path: abs, RawQuery: "_pragma=busy_timeout(5000)&_pragma=synchronous(FULL)&_txlock=immediate"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	// WAL allows readers to inspect jobs while the single writer commits
	// reservations. FULL sync keeps acknowledged billing records on disk.
	db.SetMaxOpenConns(4)
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		db.Close()
		return nil, err
	}
	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS jobs (
			id TEXT PRIMARY KEY NOT NULL,
			owner_id TEXT NOT NULL,
			account_id TEXT NOT NULL,
			model TEXT NOT NULL,
			seconds TEXT NOT NULL,
			size TEXT NOT NULL,
			status TEXT NOT NULL CHECK (status IN ('queued','in_progress','completed','failed')),
			upstream_id TEXT NOT NULL DEFAULT '',
			result_url TEXT NOT NULL DEFAULT '',
			error TEXT NOT NULL DEFAULT '',
			progress INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL,
			completed_at INTEGER NOT NULL DEFAULT 0,
			idem_key TEXT,
			request_digest TEXT NOT NULL,
			UNIQUE (owner_id, idem_key)
		);
		CREATE INDEX IF NOT EXISTS jobs_pending ON jobs(created_at)
			WHERE status IN ('queued','in_progress') AND upstream_id <> '';
		CREATE INDEX IF NOT EXISTS jobs_active_accounts ON jobs(account_id)
			WHERE status IN ('queued','in_progress');
		CREATE TABLE IF NOT EXISTS job_deletions (
			job_id TEXT PRIMARY KEY NOT NULL
		) WITHOUT ROWID;
		CREATE TABLE IF NOT EXISTS deleted_job_keys (
			digest BLOB PRIMARY KEY NOT NULL
		) WITHOUT ROWID;
		CREATE TABLE IF NOT EXISTS job_exchanges (
			job_id TEXT PRIMARY KEY NOT NULL,
			request_json TEXT NOT NULL,
			response_json TEXT,
			status_json TEXT
		) WITHOUT ROWID;
		CREATE TRIGGER IF NOT EXISTS jobs_delete_exchange AFTER DELETE ON jobs BEGIN
			DELETE FROM job_exchanges WHERE job_id=OLD.id;
		END;
		CREATE TABLE IF NOT EXISTS rotation (
			owner_id TEXT PRIMARY KEY NOT NULL,
			last_account TEXT NOT NULL
		);
		CREATE TABLE IF NOT EXISTS trial_rotation (
			owner_id TEXT PRIMARY KEY NOT NULL,
			last_account TEXT NOT NULL
		);
		CREATE TABLE IF NOT EXISTS subscription_trial_notes (
			account_id TEXT NOT NULL, workspace_id TEXT NOT NULL, plan TEXT NOT NULL,
			expires_at INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY(account_id,workspace_id,plan)
		) WITHOUT ROWID;
		CREATE TABLE IF NOT EXISTS cli_proxy_settings (
			scope TEXT PRIMARY KEY NOT NULL,
			mode TEXT NOT NULL CHECK(mode IN ('global','private','direct') AND (scope<>'' OR mode<>'global')),
			url TEXT NOT NULL CHECK((url<>'') = (mode='private')),
			revision INTEGER NOT NULL CHECK(revision>0)
		);
	`)
	if err != nil {
		db.Close()
		return nil, err
	}
	s := &Store{db: db, mediaRoot: filepath.Join(filepath.Dir(abs), "media"), archiveWake: make(chan struct{}, 1), newPoll: make(chan struct{}, 1), policyChanged: make(chan struct{}, 1)}
	if err := s.migrateScheduling(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.initMediaSettings(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.initMediaArchives(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// A disconnected image client may leave a submission waiting for its receipt.
func (s *Store) Close() error {
	s.lifecycleMu.Lock()
	s.closing = true
	s.lifecycleMu.Unlock()
	s.submitters.Wait()
	return s.db.Close()
}

const jobColumns = `id, owner_id, account_id, model, seconds, size, status,
	upstream_id, result_url, error, progress, created_at, completed_at, kind, error_http_status, credits_used, text_prompt_tokens,
	is_draft, job_workspace_id, mime_type, image_requested_size`

func scanJob(row interface{ Scan(...any) error }, extra ...any) (Job, error) {
	var j Job
	fields := []any{&j.ID, &j.OwnerID, &j.AccountID, &j.Model, &j.Seconds, &j.Size,
		&j.Status, &j.UpstreamID, &j.ResultURL, &j.Error, &j.Progress, &j.CreatedAt, &j.CompletedAt, &j.Kind, &j.ErrorHTTPStatus, &j.CreditsUsed, &j.PromptTokens,
		&j.IsDraft, &j.WorkspaceID, &j.MIMEType, &j.ImageRequestedSize}
	err := row.Scan(append(fields, extra...)...)
	return j, err
}

// Reserve records the billed account and advances rotation in one transaction.
// Replays return the original reservation, even when the pool is full.
func (s *Store) Reserve(ctx context.Context, j Job, idemKey, digest string, accounts []string, perAccountLimit, globalLimit int) (Job, bool, error) {
	return s.reserveTiered(ctx, j, idemKey, digest, accountTiers{regular: accounts}, perAccountLimit, globalLimit)
}

func (s *Store) reserveTiered(ctx context.Context, j Job, idemKey, digest string, tiers accountTiers, perAccountLimit, globalLimit int) (Job, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, false, err
	}
	defer tx.Rollback()
	if j.Kind == "" {
		j.Kind = "video"
	}
	if j.Kind != "video" {
		j.PromptTokens = nil
	}
	if idemKey != "" {
		if err := checkDeletedJobKey(ctx, tx, j.OwnerID, idemKey); err != nil {
			return Job{}, false, err
		}
		var previousDigest string
		row := tx.QueryRowContext(ctx, `SELECT `+jobColumns+`, request_digest
			FROM jobs WHERE owner_id = ? AND idem_key = ?`, j.OwnerID, idemKey)
		stored, err := scanJob(row, &previousDigest)
		if err == nil {
			if digest != previousDigest || j.Kind != stored.Kind {
				return Job{}, false, ErrConflict
			}
			return stored, false, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return Job{}, false, err
		}
	}
	account, err := nextAccount(ctx, tx, j.OwnerID, tiers, perAccountLimit, globalLimit, "")
	if err != nil {
		return Job{}, false, err
	}
	if j.CreatedAt == 0 {
		j.CreatedAt = time.Now().Unix()
	}
	row := tx.QueryRowContext(ctx, `INSERT INTO jobs
		(id, owner_id, account_id, model, seconds, size, status, created_at, idem_key, request_digest, kind, text_prompt_tokens,
		is_draft, job_workspace_id, image_requested_size)
		VALUES (?, ?, ?, ?, ?, ?, 'queued', ?, NULLIF(?, ''), ?, ?, ?, ?, ?, ?) RETURNING `+jobColumns,
		j.ID, j.OwnerID, account, j.Model, j.Seconds, j.Size, j.CreatedAt, idemKey, digest, j.Kind, j.PromptTokens,
		j.IsDraft, tiers.workspace[account], j.ImageRequestedSize)
	stored, err := scanJob(row)
	if err != nil {
		return Job{}, false, err
	}
	if err := advanceRotation(ctx, tx, stored, tiers); err != nil {
		return Job{}, false, err
	}
	exchange := exchangeFromContext(ctx)
	if exchange != nil {
		if _, err := tx.ExecContext(ctx, "INSERT INTO job_exchanges(job_id,request_json) VALUES(?,?)", stored.ID, exchange.request); err != nil {
			return Job{}, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Job{}, false, err
	}
	if exchange != nil {
		exchange.jobID = stored.ID
	}
	return stored, true, nil
}

// Called only after a confirmed rejection that submitted no generation and charged zero.
func (s *Store) reassignUnsubmitted(ctx context.Context, j Job, tiers accountTiers, perAccountLimit, globalLimit int) (Job, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, err
	}
	defer tx.Rollback()
	const pending = `owner_id=? AND id=? AND account_id=? AND status='queued' AND upstream_id=''`
	var currentAccount string
	if err := tx.QueryRowContext(ctx, `SELECT account_id FROM jobs WHERE `+pending, j.OwnerID, j.ID, j.AccountID).Scan(&currentAccount); err != nil {
		return Job{}, err
	}
	if err := checkCooldown(ctx, tx, currentAccount); err != nil {
		return Job{}, err
	}
	account, err := nextAccount(ctx, tx, j.OwnerID, tiers, perAccountLimit, globalLimit, currentAccount)
	if err != nil {
		return Job{}, err
	}
	stored, err := scanJob(tx.QueryRowContext(ctx, `UPDATE jobs SET account_id=?, job_workspace_id=? WHERE `+pending+` RETURNING `+jobColumns,
		account, tiers.workspace[account], j.OwnerID, j.ID, j.AccountID))
	if err != nil {
		return Job{}, err
	}
	if err := advanceRotation(ctx, tx, stored, tiers); err != nil {
		return Job{}, err
	}
	var eventsEnabled bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='admin_events')`).Scan(&eventsEnabled); err != nil {
		return Job{}, err
	}
	if eventsEnabled {
		_, err = tx.ExecContext(ctx, `INSERT INTO admin_events(event_time,level,event,message,account_id,job_id)
			VALUES(unixepoch(),'info','job.trial_fallback',?,?,?)`, "试用请求被拒绝，消耗 0 积分。任务转交给账号 "+account, j.AccountID, j.ID)
		if err != nil {
			return Job{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Job{}, err
	}
	return stored, nil
}

func advanceRotation(ctx context.Context, tx *sql.Tx, j Job, tiers accountTiers) error {
	table := "rotation"
	if slices.Contains(tiers.trial, j.AccountID) {
		table = "trial_rotation"
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO `+table+`(owner_id,last_account) VALUES(?,?)
		ON CONFLICT(owner_id) DO UPDATE SET last_account=excluded.last_account`, j.OwnerID, j.AccountID)
	return err
}

func rotatedAccounts(ctx context.Context, tx *sql.Tx, owner, table string, ids []string) ([]string, error) {
	if len(ids) < 2 {
		return ids, nil
	}
	var last string
	err := tx.QueryRowContext(ctx, "SELECT last_account FROM "+table+" WHERE owner_id = ?", owner).Scan(&last)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	start := slices.Index(ids, last) + 1
	ordered := make([]string, 0, len(ids))
	ordered = append(ordered, ids[start:]...)
	return append(ordered, ids[:start]...), nil
}

func nextAccount(ctx context.Context, tx *sql.Tx, owner string, tiers accountTiers, perAccountLimit, globalLimit int, previous string) (string, error) {
	trial, err := rotatedAccounts(ctx, tx, owner, "trial_rotation", tiers.trial)
	if err != nil {
		return "", err
	}
	regular, err := rotatedAccounts(ctx, tx, owner, "rotation", tiers.regular)
	if err != nil {
		return "", err
	}
	accounts := make([]string, 0, len(trial)+len(regular))
	now := time.Now().Unix()
	for _, id := range trial {
		if exp := tiers.trialExpiry[id]; exp == 0 || exp > now {
			accounts = append(accounts, id)
		}
	}
	accounts = append(accounts, regular...)
	policy, err := readPolicy(ctx, tx)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if err == nil {
		perAccountLimit, globalLimit = policy.PerAccount, policy.Global
	}
	if len(accounts) == 0 {
		if tiers.ready {
			return "", errNoEligibleAccounts
		}
		return "", ErrNoReadyAccounts
	}
	blocked := map[string]bool{}
	leases, err := tx.QueryContext(ctx, "SELECT account_id FROM account_changes WHERE expires_at > ?", time.Now().UnixMilli())
	if err != nil {
		return "", err
	}
	for leases.Next() {
		var id string
		if err := leases.Scan(&id); err != nil {
			leases.Close()
			return "", err
		}
		blocked[id] = true
	}
	if err := leases.Close(); err != nil {
		return "", err
	}
	if err := leases.Err(); err != nil {
		return "", err
	}
	rows, err := tx.QueryContext(ctx, "SELECT l.account_id,l.active,COALESCE(r.billing_key,'') FROM account_load l LEFT JOIN account_readiness r ON r.id=l.account_id WHERE l.active>0")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var total int
	var previousKey string
	load := make(map[string]int)
	groupLoad := map[string]int{}
	for rows.Next() {
		var account string
		var active int
		var key string
		if err := rows.Scan(&account, &active, &key); err != nil {
			return "", err
		}
		// A transfer brings its existing slot. Exclude that slot from all three
		// counters, while retaining the rejected workspace to skip its aliases.
		if previous != "" && account == previous {
			active--
			previousKey = key
		}
		load[account] = active
		if key != "" {
			groupLoad[key] += active
		}
		total += active
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if globalLimit > 0 && total >= globalLimit {
		return "", ErrCapacity
	}
	unavailable := 0
	ineligible := 0
	for _, account := range accounts {
		if previous != "" && (account == previous || (tiers.workspace[previous] != "" && tiers.workspace[account] == tiers.workspace[previous])) {
			ineligible++
			continue
		}
		if blocked[account] {
			unavailable++
			continue
		}
		if perAccountLimit > 0 && load[account] >= perAccountLimit {
			continue
		}
		var retired, ready, markedTrial bool
		var key string
		binding, checkNote := tiers.paidNoteBindings[account]
		// Validate the account again under the same write lock used to mark
		// it deleting or start OAuth, even if the caller has a stale cached list.
		// A manual trial ending does not establish that paid billing has started.
		// The note also protects other logins verified against that billing identity.
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM managed_accounts WHERE id=c.id AND state<>'active'),
			COALESCE(r.ready,1),COALESCE(r.billing_key,''),
			CASE WHEN NOT ? THEN 0
			WHEN ? THEN EXISTS(SELECT 1 FROM subscription_trial_notes WHERE account_id=c.id)
			ELSE EXISTS(SELECT 1 FROM subscription_trial_notes n WHERE n.workspace_id=? AND n.plan=?
				AND n.account_id IN (
					SELECT c.id UNION ALL SELECT id FROM account_readiness
					WHERE billing_key=r.billing_key AND billing_key<>''
				)) END
			FROM (SELECT ? AS id) c LEFT JOIN account_readiness r ON r.id=c.id`,
			checkNote, binding.workspace == "" && binding.plan == "", binding.workspace, binding.plan, account).Scan(&retired, &ready, &key, &markedTrial)
		if err != nil {
			return "", err
		}
		if retired || (owner == "pool" && !ready) {
			unavailable++
			continue
		}
		if markedTrial || (key != "" && key == previousKey) {
			ineligible++
			continue
		}
		if perAccountLimit > 0 && key != "" && groupLoad[key] >= perAccountLimit {
			continue
		}
		return account, checkCooldown(ctx, tx, account)
	}
	if ineligible == len(accounts) {
		return "", errNoEligibleAccounts
	}
	if owner == "pool" && unavailable+ineligible == len(accounts) {
		return "", ErrNoReadyAccounts
	}
	return "", ErrCapacity
}

func (s *Store) Get(ctx context.Context, owner, id string) (Job, error) {
	return scanJob(s.db.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE owner_id=? AND id=?
		AND NOT EXISTS(SELECT 1 FROM job_deletions WHERE job_id=jobs.id)`, owner, id))
}

func (s *Store) Submitted(ctx context.Context, owner, id, upstream string) error {
	if upstream == "" {
		return errors.New("upstream task ID is empty")
	}
	result, err := s.db.ExecContext(ctx, `UPDATE jobs SET next_poll_ms = CASE WHEN upstream_id = '' THEN ? ELSE next_poll_ms END, upstream_id = ?
		WHERE owner_id = ? AND id = ? AND (upstream_id = ? OR (upstream_id = '' AND status = 'queued'))`,
		time.Now().UnixMilli(), upstream, owner, id, upstream)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return sql.ErrNoRows
	}
	signalScheduler(s.newPoll)
	return err
}

// Update tolerates out-of-order status replies from overlapping reads. A newer
// signed output URL may replace an older URL for the same completed job.
// Once EXR output is known, a reply containing only rawUrl must not replace it
// with the unprocessed source video.
func (s *Store) Update(ctx context.Context, owner, id string, state JobState) error {
	switch state.Status {
	case "queued", "in_progress":
		state.CreditsUsed = nil
	case "failed":
	case "completed":
		state.Progress = 100
	default:
		return fmt.Errorf("unknown job status %q", state.Status)
	}
	var seconds, size string
	if state.Status == "completed" && state.VideoOutput != nil {
		seconds, size = state.VideoOutput.values()
	}
	state.MIMEType = canonicalVideoMIME(state.MIMEType)
	_, err := s.db.ExecContext(ctx, `UPDATE jobs SET status = ?,
		progress = MAX(progress, ?),
		result_url = CASE WHEN ? = 'completed' AND ? <> '' AND (mime_type<>'application/zip' OR ?='application/zip') THEN ? ELSE result_url END,
		mime_type = CASE WHEN kind='video' AND ?='completed' AND ?<>'' THEN
			CASE WHEN mime_type='application/zip' AND ?<>'application/zip' THEN mime_type
			WHEN ?<>'' OR result_url<>? THEN ? ELSE mime_type END ELSE mime_type END,
		error = CASE WHEN ? = 'failed' AND ? <> '' THEN ? ELSE error END,
		credits_used = COALESCE(credits_used, ?),
		seconds = CASE WHEN kind='video' AND ?<>'' THEN ? ELSE seconds END,
		size = CASE WHEN kind='video' AND ?<>'' THEN ? ELSE size END,
		completed_at = CASE WHEN ? IN ('completed','failed') AND completed_at = 0 THEN ? ELSE completed_at END
		WHERE owner_id = ? AND id = ? AND upstream_id <> ''
		  AND (status = 'queued' OR (status = 'in_progress' AND ? <> 'queued') OR status = ?)`,
		state.Status, min(max(state.Progress, 0), 100), state.Status, state.ResultURL, state.MIMEType, state.ResultURL,
		state.Status, state.ResultURL, state.MIMEType, state.MIMEType, state.ResultURL, state.MIMEType,
		state.Status, state.Error, state.Error, validPayment(state.CreditsUsed), seconds, seconds, size, size, state.Status, time.Now().Unix(), owner, id, state.Status, state.Status)
	if err == nil && (state.Status == "completed" || state.Status == "failed") {
		s.notifyTerminal(id)
		if state.Status == "completed" {
			signalScheduler(s.archiveWake)
		}
	}
	return err
}

func (s *Store) Fail(ctx context.Context, owner, id, message string) error {
	return s.failWithStatus(ctx, owner, id, message, 0)
}

func (s *Store) failWithStatus(ctx context.Context, owner, id, message string, status int, beforeGeneration ...bool) error {
	var credits *float64
	if len(beforeGeneration) == 1 && beforeGeneration[0] {
		credits = new(float64)
	}
	_, err := s.db.ExecContext(ctx, `UPDATE jobs SET status = 'failed', error = ?, error_http_status = ?, completed_at = ?, credits_used=COALESCE(credits_used,?)
		WHERE owner_id = ? AND id = ? AND upstream_id = '' AND status = 'queued'`,
		message, status, time.Now().Unix(), credits, owner, id)
	if err == nil {
		s.notifyTerminal(id)
	}
	return err
}

// RecoverInterrupted is called before accepting traffic. A process can die
// between upstream acceptance and recording the upstream ID. Reissuing the
// generation here could spend a second set of credits.
func (s *Store) RecoverInterrupted(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `UPDATE jobs SET status = 'failed', completed_at = ?,
		error = 'Submission outcome unknown after restart. Check the generation history before creating another job.'
		WHERE status = 'queued' AND upstream_id = ''`, time.Now().Unix())
	return err
}
