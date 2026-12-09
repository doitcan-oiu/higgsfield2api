package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"net/http"
)

var (
	errJobActive      = errors.New("任务正在运行，完成后可以删除")
	errJobMediaBusy   = errors.New("媒体文件正在写入，请稍后重试")
	errJobMediaDelete = errors.New("媒体文件清理未完成，任务记录已保留，请重试删除")
	errDeletedJobKey  = errors.New("此幂等键对应的任务已删除")
)

// Retain only a digest after deletion so an SDK replay cannot create a new
// billable job. The same client key in a different project remains independent.
func deletedJobKeyDigest(owner, key string) []byte {
	digest := sha256.Sum256([]byte(owner + "\x00" + key))
	return digest[:]
}

func checkDeletedJobKey(ctx context.Context, q policyReader, owner, key string) error {
	var deleted bool
	if err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM deleted_job_keys WHERE digest=?)", deletedJobKeyDigest(owner, key)).Scan(&deleted); err != nil {
		return err
	}
	if deleted {
		return errDeletedJobKey
	}
	return nil
}

func writeDeletedJobConflict(w http.ResponseWriter) {
	w.Header().Set("x-should-retry", "false")
	apiError(w, http.StatusConflict, "job_deleted", errDeletedJobKey.Error())
}

func (s *Store) beginJobDeletion(ctx context.Context, id string) (Job, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, err
	}
	defer tx.Rollback()
	var key string
	j, err := scanJob(tx.QueryRowContext(ctx, "SELECT "+jobColumns+",COALESCE(idem_key,'') FROM jobs WHERE id=?", id), &key)
	if err != nil {
		return Job{}, err
	}
	if j.Status != "completed" && j.Status != "failed" {
		return Job{}, errJobActive
	}
	var busy bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM media_archives WHERE job_id=? AND lease<>'' AND due_at>unixepoch())
		OR EXISTS(SELECT 1 FROM job_media_writers WHERE job_id=? AND expires_at>unixepoch())`, id, id).Scan(&busy); err != nil {
		return Job{}, err
	}
	if busy {
		return Job{}, errJobMediaBusy
	}
	if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO job_deletions(job_id) VALUES (?)", id); err != nil {
		return Job{}, err
	}
	if key != "" {
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO deleted_job_keys(digest) VALUES (?)", deletedJobKeyDigest(j.OwnerID, key)); err != nil {
			return Job{}, err
		}
	}
	return j, tx.Commit()
}

func (g *gateway) deleteJob(ctx context.Context, id string) error {
	j, err := g.store.beginJobDeletion(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// External deletes may take time. Keep the durable write fence and the
	// object inventory until every delete succeeds, including across restarts.
	if err := g.deleteJobMedia(ctx, j); err != nil {
		// A concurrent DELETE may already have removed both the job and its fence.
		var exists bool
		if checkErr := g.store.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM jobs WHERE id=?)", id).Scan(&exists); checkErr == nil && !exists {
			return nil
		}
		if errors.Is(err, errJobMediaBusy) {
			return err
		}
		return errors.Join(errJobMediaDelete, err)
	}
	tx, err := g.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Removing archives first lets the storage summary trigger read jobs.kind.
	for _, query := range []string{
		"DELETE FROM job_media_writers WHERE job_id=?",
		"DELETE FROM job_media_objects WHERE job_id=?",
		"DELETE FROM media_archives WHERE job_id=?",
		"DELETE FROM job_deletions WHERE job_id=?",
		"DELETE FROM jobs WHERE id=?",
	} {
		if _, err := tx.ExecContext(ctx, query, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (c *console) deleteJob(w http.ResponseWriter, r *http.Request) {
	err := c.g.deleteJob(r.Context(), r.PathValue("id"))
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, errJobActive), errors.Is(err, errJobMediaBusy):
		apiError(w, http.StatusConflict, "job_busy", err.Error())
	case errors.Is(err, errJobMediaDelete):
		apiError(w, http.StatusBadGateway, "media_delete_failed", errJobMediaDelete.Error())
	default:
		c.respond(w, nil, err)
	}
}
