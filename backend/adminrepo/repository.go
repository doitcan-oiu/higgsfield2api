// Package adminrepo provides read models and structured audit events for the console.
package adminrepo

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"higgsfield2api/backend/internal/errtext"
)

type Repository struct{ db *sql.DB }

func Open(ctx context.Context, db *sql.DB) (*Repository, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS admin_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT, event_time INTEGER NOT NULL,
			level TEXT NOT NULL, event TEXT NOT NULL, message TEXT NOT NULL,
			account_id TEXT NOT NULL DEFAULT '', job_id TEXT NOT NULL DEFAULT ''
		);
		CREATE INDEX IF NOT EXISTS admin_events_account ON admin_events(account_id, id DESC);
		CREATE INDEX IF NOT EXISTS admin_events_level ON admin_events(level, id DESC);
		CREATE INDEX IF NOT EXISTS admin_events_job ON admin_events(job_id) WHERE job_id<>'';
		CREATE TRIGGER IF NOT EXISTS admin_job_deleted AFTER DELETE ON jobs BEGIN
			DELETE FROM admin_events WHERE job_id=OLD.id AND job_id<>'';
		END;
		CREATE INDEX IF NOT EXISTS jobs_admin_created ON jobs(created_at DESC,id DESC);
		CREATE INDEX IF NOT EXISTS jobs_admin_kind_created ON jobs(kind,created_at DESC,id DESC);
		CREATE INDEX IF NOT EXISTS jobs_admin_status ON jobs(status,created_at DESC,id DESC);
		CREATE INDEX IF NOT EXISTS jobs_admin_account ON jobs(account_id,created_at DESC,id DESC);
		CREATE TRIGGER IF NOT EXISTS admin_job_created AFTER INSERT ON jobs BEGIN
			INSERT INTO admin_events(event_time, level, event, message, account_id, job_id)
			VALUES(unixepoch(), 'info', 'job.queued', '任务已分配，等待上游接单', NEW.account_id, NEW.id);
		END;
		DROP TRIGGER IF EXISTS admin_job_status;
		CREATE TRIGGER IF NOT EXISTS admin_job_status_v2 AFTER UPDATE OF status ON jobs
		WHEN NEW.status <> OLD.status BEGIN
			INSERT INTO admin_events(event_time, level, event, message, account_id, job_id)
			VALUES(unixepoch(), CASE WHEN NEW.status='failed' THEN 'error' ELSE 'info' END,
				'job.' || NEW.status,
				CASE NEW.status WHEN 'completed' THEN '生成任务已完成' WHEN 'failed' THEN '任务失败，详情可在任务列表查看'
				WHEN 'in_progress' THEN '上游已开始处理任务' ELSE '任务状态已更新' END,
				NEW.account_id,NEW.id);
		END;
		CREATE TRIGGER IF NOT EXISTS admin_events_retention AFTER INSERT ON admin_events
		WHEN NEW.id % 256 = 0 BEGIN
			DELETE FROM admin_events WHERE id <= NEW.id - 20000;
		END;
	`)
	if err != nil {
		return nil, err
	}
	if err = initMediaTotals(ctx, tx); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return &Repository{db}, nil
}

func (r *Repository) Record(ctx context.Context, level, event, message, account, job string) error {
	_, err := r.db.ExecContext(ctx, `INSERT INTO admin_events(event_time,level,event,message,account_id,job_id)
		SELECT unixepoch(),?,?,?,?,? WHERE ?='' OR EXISTS(SELECT 1 FROM jobs WHERE id=?)`, level, event, message, account, job, job, job)
	return err
}

const MaxEventDeletion = 100

var ErrEventIDs = errors.New("请选择 1 至 100 个正整数日志 ID")

// DeleteEvents only affects the supplied primary keys. Concurrent retention
// or a replay can legitimately produce fewer deletions than requested.
func (r *Repository) DeleteEvents(ctx context.Context, ids []int64) (int64, error) {
	if len(ids) == 0 || len(ids) > MaxEventDeletion {
		return 0, ErrEventIDs
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		if id <= 0 {
			return 0, ErrEventIDs
		}
		args[i] = id
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	result, err := tx.ExecContext(ctx, "DELETE FROM admin_events WHERE id IN ("+placeholders+")", args...)
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

type Job struct {
	ID          string   `json:"id"`
	OwnerID     string   `json:"owner_id"`
	AccountID   string   `json:"account_id"`
	Kind        string   `json:"kind"`
	Model       string   `json:"model"`
	Seconds     string   `json:"seconds"`
	Size        string   `json:"size"`
	Status      string   `json:"status"`
	Progress    int      `json:"progress"`
	CreatedAt   int64    `json:"created_at"`
	CompletedAt int64    `json:"completed_at"`
	Error       string   `json:"error"`
	CreditsUsed *float64 `json:"credits_used"`
}

type Event struct {
	ID          int64    `json:"id"`
	Time        int64    `json:"time"`
	Level       string   `json:"level"`
	Event       string   `json:"event"`
	Message     string   `json:"message"`
	AccountID   string   `json:"account_id,omitempty"`
	JobID       string   `json:"job_id,omitempty"`
	JobStatus   string   `json:"job_status,omitempty"`
	CreditsUsed *float64 `json:"credits_used"`
}

type Page[T any] struct {
	Items []T `json:"items"`
	Total int `json:"total"`
	Page  int `json:"page"`
	Limit int `json:"limit"`
}
type Filters struct {
	Page, Limit                  int
	State, Account, Search, Kind string
}

// SQL identifiers are fixed by the caller. All user-supplied filters are bound values.
func list[T any](ctx context.Context, db *sql.DB, f Filters, table, columns, stateColumn, order, searchColumns string, scan func(*sql.Rows) (T, error)) (Page[T], error) {
	out := Page[T]{Items: []T{}, Page: f.Page, Limit: f.Limit}
	if f.Page < 1 || f.Page > 1000000 || f.Limit < 1 || f.Limit > 100 || len(f.Search) > 160 {
		return out, errors.New("invalid pagination or search")
	}
	var args []any
	clauses := []string{"1=1"}
	if f.Kind != "" {
		if table != "jobs" || (f.Kind != "image" && f.Kind != "video") {
			return out, errors.New("invalid job type")
		}
		clauses = append(clauses, "kind=?")
		args = append(args, f.Kind)
	}
	if f.State != "" {
		clauses = append(clauses, stateColumn+"=?")
		args = append(args, f.State)
	}
	if f.Account != "" {
		clauses = append(clauses, "account_id=?")
		args = append(args, f.Account)
	}
	if f.Search != "" {
		var terms []string
		for _, col := range strings.Fields(searchColumns) {
			terms = append(terms, "instr("+col+", ?) > 0")
			args = append(args, f.Search)
		}
		clauses = append(clauses, "("+strings.Join(terms, " OR ")+")")
	}
	where := " FROM " + table + " WHERE " + strings.Join(clauses, " AND ")
	if err := db.QueryRowContext(ctx, "SELECT count(*)"+where, args...).Scan(&out.Total); err != nil {
		return out, err
	}
	rows, err := db.QueryContext(ctx, "SELECT "+columns+where+" ORDER BY "+order+" LIMIT ? OFFSET ?", append(args, f.Limit, (f.Page-1)*f.Limit)...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		row, err := scan(rows)
		if err != nil {
			return out, err
		}
		out.Items = append(out.Items, row)
	}
	return out, rows.Err()
}
func (r *Repository) Jobs(ctx context.Context, f Filters) (Page[Job], error) {
	const columns = `id,owner_id,account_id,kind,model,seconds,COALESCE(NULLIF(image_requested_size,''),size),
		status,progress,created_at,completed_at,error,credits_used`
	return list(ctx, r.db, f, "jobs", columns, "status", "created_at DESC,id DESC", "id owner_id model", func(rows *sql.Rows) (Job, error) {
		var j Job
		err := rows.Scan(&j.ID, &j.OwnerID, &j.AccountID, &j.Kind, &j.Model, &j.Seconds, &j.Size, &j.Status, &j.Progress, &j.CreatedAt, &j.CompletedAt, &j.Error, &j.CreditsUsed)
		j.Error = errtext.Public(j.Error)
		return j, err
	})
}
func (r *Repository) Events(ctx context.Context, f Filters) (Page[Event], error) {
	const columns = `id,event_time,level,event,message,account_id,job_id,
		COALESCE((SELECT status FROM jobs WHERE id=admin_events.job_id),''),
		CASE WHEN event='job.trial_fallback' OR (event='generation.unlimited_unavailable' AND job_id='') THEN 0
		WHEN event='job.queued' AND EXISTS(SELECT 1 FROM jobs WHERE id=admin_events.job_id AND account_id<>admin_events.account_id) THEN 0
		ELSE (SELECT credits_used FROM jobs WHERE id=admin_events.job_id) END`
	return list(ctx, r.db, f, "admin_events", columns, "level", "id DESC", "event message account_id job_id", func(rows *sql.Rows) (Event, error) {
		var e Event
		err := rows.Scan(&e.ID, &e.Time, &e.Level, &e.Event, &e.Message, &e.AccountID, &e.JobID, &e.JobStatus, &e.CreditsUsed)
		if e.Level == "warn" || e.Level == "error" {
			e.Message = errtext.Public(e.Message)
		}
		return e, err
	})
}

type AccountState struct {
	Active                          int
	CooldownUntil, MaintenanceUntil int64
}

// Counts and operational holds are small per-worker tables, including when
// the gateway has accumulated a large history of completed jobs.
func (r *Repository) AccountStates(ctx context.Context) (map[string]AccountState, error) {
	now := time.Now().UnixMilli()
	rows, err := r.db.QueryContext(ctx, `
		SELECT account_id, SUM(busy), MAX(cooldown), MAX(maintenance) FROM (
			SELECT account_id, active AS busy, 0 AS cooldown, 0 AS maintenance FROM account_load WHERE active>0
			UNION ALL SELECT account_id,0,until_ms,0 FROM account_cooldowns WHERE until_ms>?
			UNION ALL SELECT account_id,0,0,expires_at FROM account_changes WHERE expires_at>?
		) GROUP BY account_id`, now, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	states := map[string]AccountState{}
	for rows.Next() {
		var id string
		var state AccountState
		if err = rows.Scan(&id, &state.Active, &state.CooldownUntil, &state.MaintenanceUntil); err != nil {
			return nil, err
		}
		state.CooldownUntil /= 1000
		state.MaintenanceUntil /= 1000
		states[id] = state
	}
	return states, rows.Err()
}

type Bucket struct {
	Time      int64 `json:"time"`
	Total     int   `json:"total"`
	Completed int   `json:"completed"`
	Failed    int   `json:"failed"`
	Image     int   `json:"image"`
	Video     int   `json:"video"`
}

type KindStats struct {
	Total     int `json:"total"`
	Queued    int `json:"queued"`
	Running   int `json:"running"`
	Completed int `json:"completed"`
	Failed    int `json:"failed"`
	// The denominator excludes older records without a valid completion time.
	TimedCount     int   `json:"timed_count"`
	ElapsedSeconds int64 `json:"elapsed_seconds"`
}

type Activity struct {
	Series []Bucket
	ByKind map[string]*KindStats
}

func (r *Repository) Activity(ctx context.Context, period string, now time.Time) (Activity, error) {
	step, count := int64(3600), 24
	switch period {
	case "24h":
	case "7d":
		step, count = 86400, 7
	default:
		return Activity{}, fmt.Errorf("unsupported range %q", period)
	}
	end := now.Unix() + 1
	start := end - step*int64(count)
	data := Activity{Series: make([]Bucket, count), ByKind: map[string]*KindStats{"image": {}, "video": {}}}
	for i := range data.Series {
		data.Series[i].Time = start + int64(i)*step
	}
	rows, err := r.db.QueryContext(ctx, `SELECT (created_at-?)/?,kind,COUNT(*),
		SUM(status='queued'),SUM(status='in_progress'),SUM(status='completed'),SUM(status='failed'),
		COUNT(*) FILTER (WHERE status='completed' AND completed_at>0 AND completed_at>=created_at),
		COALESCE(SUM(completed_at-created_at) FILTER (WHERE status='completed' AND completed_at>0 AND completed_at>=created_at),0)
		FROM jobs WHERE created_at>=? AND created_at<? GROUP BY 1,2`, start, step, start, end)
	if err != nil {
		return Activity{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var i int
		var kind string
		var part KindStats
		if err := rows.Scan(&i, &kind, &part.Total, &part.Queued, &part.Running, &part.Completed, &part.Failed, &part.TimedCount, &part.ElapsedSeconds); err != nil {
			return Activity{}, err
		}
		stats := data.ByKind[kind]
		bucket := &data.Series[i]
		bucket.Total += part.Total
		bucket.Completed += part.Completed
		bucket.Failed += part.Failed
		if kind == "image" {
			bucket.Image += part.Total
		} else {
			bucket.Video += part.Total
		}
		stats.Total += part.Total
		stats.Queued += part.Queued
		stats.Running += part.Running
		stats.Completed += part.Completed
		stats.Failed += part.Failed
		stats.TimedCount += part.TimedCount
		stats.ElapsedSeconds += part.ElapsedSeconds
	}
	return data, rows.Err()
}
