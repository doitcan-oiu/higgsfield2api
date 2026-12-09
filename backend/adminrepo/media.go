package adminrepo

import (
	"context"
	"database/sql"
	"fmt"
)

type MediaTotals struct {
	Files    int64 `json:"files"`
	Bytes    int64 `json:"bytes"`
	Pending  int64 `json:"pending"`
	Retrying int64 `json:"retrying"`
}

// Keep the read path constant as the archive grows. The initial backfill and
// trigger installation share a write transaction, including on existing databases.
func initMediaTotals(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS admin_media_totals (
		kind TEXT PRIMARY KEY, files INTEGER NOT NULL DEFAULT 0, bytes INTEGER NOT NULL DEFAULT 0,
		pending INTEGER NOT NULL DEFAULT 0, retrying INTEGER NOT NULL DEFAULT 0
	)`); err != nil {
		return err
	}
	var initialized bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM admin_media_totals)").Scan(&initialized); err != nil {
		return err
	}
	if !initialized {
		_, err := tx.ExecContext(ctx, `INSERT INTO admin_media_totals(kind) VALUES ('image'),('video');
			UPDATE admin_media_totals SET files=t.files, bytes=t.bytes, pending=t.pending, retrying=t.retrying
			FROM (
				SELECT j.kind, SUM(a.ready=1) AS files, SUM(a.ready * a.size_bytes) AS bytes,
					SUM(a.ready=0 AND a.failures=0) AS pending, SUM(a.ready=0 AND a.failures>0) AS retrying
				FROM media_archives a JOIN jobs j ON j.id=a.job_id GROUP BY j.kind
			) t WHERE admin_media_totals.kind=t.kind;`)
		if err != nil {
			return err
		}
	}
	// The arguments below are fixed SQL trigger references and arithmetic operators.
	delta := func(row, op string) string {
		return fmt.Sprintf(`UPDATE admin_media_totals SET
			files=files %[2]s (%[1]s.ready=1), bytes=bytes %[2]s (%[1]s.ready * %[1]s.size_bytes),
			pending=pending %[2]s (%[1]s.ready=0 AND %[1]s.failures=0),
			retrying=retrying %[2]s (%[1]s.ready=0 AND %[1]s.failures>0)
			WHERE kind=(SELECT kind FROM jobs WHERE id=%[1]s.job_id);`, row, op)
	}
	add, remove := delta("NEW", "+"), delta("OLD", "-")
	_, err := tx.ExecContext(ctx, `CREATE TRIGGER IF NOT EXISTS admin_media_insert AFTER INSERT ON media_archives
		BEGIN `+add+` END;
		CREATE TRIGGER IF NOT EXISTS admin_media_delete AFTER DELETE ON media_archives
		BEGIN `+remove+` END;
		CREATE TRIGGER IF NOT EXISTS admin_media_change AFTER UPDATE OF ready, size_bytes, failures ON media_archives
		WHEN NEW.ready != OLD.ready OR NEW.size_bytes != OLD.size_bytes OR (NEW.failures>0) != (OLD.failures>0)
		BEGIN `+remove+add+` END;`)
	return err
}

func (r *Repository) MediaTotals(ctx context.Context) (map[string]MediaTotals, error) {
	rows, err := r.db.QueryContext(ctx, "SELECT kind,files,bytes,pending,retrying FROM admin_media_totals")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	totals := make(map[string]MediaTotals, 2)
	for rows.Next() {
		var kind string
		var v MediaTotals
		if err := rows.Scan(&kind, &v.Files, &v.Bytes, &v.Pending, &v.Retrying); err != nil {
			return nil, err
		}
		totals[kind] = v
	}
	return totals, rows.Err()
}
