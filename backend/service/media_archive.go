package service

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The trigger snapshots the destination in the same transaction as generation
// completion. A provider URL refresh or process restart cannot enqueue twice.
func (s *Store) initMediaArchives() error {
	_, err := s.db.Exec(`
	CREATE TABLE IF NOT EXISTS media_archives (
		job_id TEXT PRIMARY KEY, profile_id INTEGER NOT NULL REFERENCES media_storage_profiles(id),
		ready INTEGER NOT NULL DEFAULT 0, object_key TEXT NOT NULL DEFAULT '', content_type TEXT NOT NULL DEFAULT '',
		size_bytes INTEGER NOT NULL DEFAULT 0, failures INTEGER NOT NULL DEFAULT 0,
		due_at INTEGER NOT NULL DEFAULT 0, lease TEXT NOT NULL DEFAULT '', last_error TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX IF NOT EXISTS media_archive_due ON media_archives(due_at, job_id) WHERE ready=0;
	CREATE TABLE IF NOT EXISTS job_media_objects (
		job_id TEXT NOT NULL, profile_id INTEGER NOT NULL, object_key TEXT NOT NULL,
		PRIMARY KEY(job_id,profile_id,object_key)
	);
	CREATE TABLE IF NOT EXISTS job_media_writers (
		token TEXT PRIMARY KEY, job_id TEXT NOT NULL, expires_at INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS job_media_writer_job ON job_media_writers(job_id,expires_at);
	CREATE TRIGGER IF NOT EXISTS media_archive_on_completion AFTER UPDATE OF status ON jobs
	WHEN NEW.status='completed' AND OLD.status!='completed' BEGIN
		INSERT OR IGNORE INTO media_archives(job_id,profile_id)
		SELECT NEW.id,profile_id FROM media_settings WHERE id=1 AND
		((NEW.kind='image' AND proxy_images) OR (NEW.kind='video' AND proxy_videos));
	END;`)
	return err
}

type mediaArchive struct {
	Status    string `json:"status"`
	Backend   string `json:"backend,omitempty"`
	Attempts  int    `json:"attempts"`
	Bytes     int64  `json:"bytes"`
	Message   string `json:"message,omitempty"`
	profileID int64
	key, mime string
}

func (s *Store) readArchive(ctx context.Context, id string) (mediaArchive, error) {
	var a mediaArchive
	err := s.db.QueryRowContext(ctx, `SELECT CASE WHEN a.ready THEN 'ready' WHEN a.failures>0 THEN 'retrying' ELSE 'pending' END,
		p.backend,a.failures,a.size_bytes,a.last_error,a.profile_id,a.object_key,a.content_type
		FROM media_archives a JOIN media_storage_profiles p ON p.id=a.profile_id WHERE job_id=?`, id).
		Scan(&a.Status, &a.Backend, &a.Attempts, &a.Bytes, &a.Message, &a.profileID, &a.key, &a.mime)
	return a, err
}

// Historical results are copied on first use if the admin enabled their type.
// Saving settings alone does not initiate a bulk transfer of old jobs.
func (s *Store) mediaForJob(ctx context.Context, j Job, enqueue bool) (mediaArchive, error) {
	a, err := s.readArchive(ctx, j.ID)
	if !errors.Is(err, sql.ErrNoRows) {
		return a, err
	}
	settings, err := s.mediaSettings(ctx)
	if err != nil {
		return a, err
	}
	enabled := (j.Kind == "video" && settings.ProxyVideos) || (j.Kind == "image" && settings.ProxyImages)
	if !enabled || j.Status != "completed" {
		return mediaArchive{Status: "off"}, nil
	}
	if !enqueue {
		return mediaArchive{Status: "available"}, nil
	}
	_, err = s.db.ExecContext(ctx, `INSERT OR IGNORE INTO media_archives(job_id,profile_id)
		SELECT j.id,m.profile_id FROM jobs j JOIN media_settings m ON m.id=1
		WHERE j.id=? AND j.owner_id=? AND j.status='completed'
		AND NOT EXISTS (SELECT 1 FROM job_deletions d WHERE d.job_id=j.id)
		AND ((j.kind='image' AND m.proxy_images) OR (j.kind='video' AND m.proxy_videos))`, j.ID, j.OwnerID)
	if err != nil {
		return a, err
	}
	signalScheduler(s.archiveWake)
	a, err = s.readArchive(ctx, j.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return mediaArchive{Status: "off"}, nil
	}
	return a, err
}

var errMediaPending = errors.New("media copy is pending")
var errMediaRetrying = errors.New("media copy is being retried")

// An administrator requesting a share can recover a failed copy after correcting
// its destination. Leave successful copies, active transfers and disabled types alone.
func (s *Store) retryMediaAtCurrentDestination(ctx context.Context, j Job) error {
	result, err := s.db.ExecContext(ctx, `UPDATE media_archives AS a
		SET profile_id=m.profile_id, failures=0, due_at=0, last_error=''
		FROM media_settings AS m
		WHERE a.job_id=? AND a.ready=0 AND a.failures>0 AND a.lease='' AND m.id=1
		AND NOT EXISTS (SELECT 1 FROM job_deletions d WHERE d.job_id=a.job_id)
		AND a.profile_id<>m.profile_id AND ((?='image' AND m.proxy_images) OR (?='video' AND m.proxy_videos))`, j.ID, j.Kind, j.Kind)
	if err == nil {
		if n, _ := result.RowsAffected(); n != 0 {
			signalScheduler(s.archiveWake)
		}
	}
	return err
}

func (s *Store) awaitMedia(ctx context.Context, j Job, limit time.Duration) (mediaArchive, error) {
	a, err := s.mediaForJob(ctx, j, true)
	if err != nil || a.Status == "off" || a.Status == "ready" {
		return a, err
	}
	if a.Status == "retrying" {
		return a, errMediaRetrying
	}
	ch, release := s.watchJob("media:" + j.ID)
	defer release()
	// Watch first, then recheck to cover a transfer that just finished.
	a, err = s.readArchive(ctx, j.ID)
	if err != nil {
		return a, err
	}
	if a.Status == "pending" {
		timer := time.NewTimer(limit)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return a, ctx.Err()
		case <-timer.C:
			return a, errMediaPending
		case <-ch:
			a, err = s.readArchive(ctx, j.ID)
			if err != nil {
				return a, err
			}
		}
	}
	switch a.Status {
	case "ready":
		return a, nil
	case "retrying":
		return a, errMediaRetrying
	default:
		return a, errMediaPending
	}
}

type mediaLease struct {
	id, token string
	profileID int64
	failures  int
}

func (s *Store) claimMedia(ctx context.Context) (mediaLease, error) {
	var lease mediaLease
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return lease, err
	}
	lease.token = hex.EncodeToString(token[:])
	now := time.Now().Unix()
	err := s.db.QueryRowContext(ctx, `UPDATE media_archives SET lease=?,due_at=?
		WHERE job_id=(SELECT a.job_id FROM media_archives a WHERE ready=0 AND due_at<=?
			AND NOT EXISTS (SELECT 1 FROM job_deletions d WHERE d.job_id=a.job_id)
			ORDER BY due_at,job_id LIMIT 1)
		RETURNING job_id,profile_id,failures`, lease.token, now+60, now).Scan(&lease.id, &lease.profileID, &lease.failures)
	return lease, err
}

func (g *gateway) archiveWorker(ctx context.Context, clean bool) {
	nextClean := time.Time{}
	for ctx.Err() == nil {
		if clean && time.Now().After(nextClean) {
			g.store.cleanupMediaStaging()
			nextClean = time.Now().Add(time.Hour)
		}
		lease, err := g.store.claimMedia(ctx)
		if err == nil {
			g.copyLeasedMedia(ctx, lease)
			continue
		}
		if ctx.Err() != nil {
			return
		}
		if !errors.Is(err, sql.ErrNoRows) {
			log.Printf("media archive queue: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-g.store.archiveWake:
		case <-time.After(3 * time.Second):
		}
	}
}

func (s *Store) cleanupMediaStaging() {
	dir := filepath.Join(s.mediaRoot, ".staging")
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "transfer-") || !entry.Type().IsRegular() {
			continue
		}
		if info, err := entry.Info(); err == nil && time.Since(info.ModTime()) > time.Hour {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}

func (g *gateway) copyLeasedMedia(parent context.Context, l mediaLease) {
	ctx, cancel := context.WithTimeout(parent, 25*time.Minute)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(15 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				res, err := g.store.db.ExecContext(ctx, "UPDATE media_archives SET due_at=? WHERE job_id=? AND lease=?", time.Now().Unix()+60, l.id, l.token)
				if err != nil {
					cancel()
					return
				}
				if n, _ := res.RowsAffected(); n != 1 {
					cancel()
					return
				}
			}
		}
	}()
	var key, mime string
	var size int64
	j, err := scanJob(g.store.db.QueryRowContext(ctx, "SELECT "+jobColumns+" FROM jobs WHERE id=?", l.id))
	message := "无法读取任务或存储配置"
	if err == nil {
		var profile mediaStorageProfile
		profile, err = g.store.mediaStorageProfile(ctx, l.profileID)
		if err == nil {
			key, mime, size, message, err = g.copyMedia(ctx, j, profile)
		}
	}
	cancel()
	<-done
	save, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	var result sql.Result
	if err == nil {
		result, err = g.store.db.ExecContext(save, `UPDATE media_archives SET ready=1,object_key=?,content_type=?,size_bytes=?,lease='',due_at=0,last_error=''
			WHERE job_id=? AND lease=?`, key, mime, size, l.id, l.token)
	} else if parent.Err() != nil {
		result, err = g.store.db.ExecContext(save, "UPDATE media_archives SET lease='',due_at=0 WHERE job_id=? AND lease=?", l.id, l.token)
	} else {
		delay := min(900, 5<<min(l.failures, 8))
		result, err = g.store.db.ExecContext(save, `UPDATE media_archives SET failures=failures+1,due_at=?,lease='',last_error=? WHERE job_id=? AND lease=?`, time.Now().Unix()+int64(delay), message, l.id, l.token)
		if err == nil && g.events != nil && (l.failures == 0 || l.failures == 3) {
			_ = g.events.Record(save, "warn", "media.retry", message+"，将自动重试", j.AccountID, l.id)
		}
	}
	if err != nil {
		log.Printf("media archive commit failed for %s: %v", l.id, err)
		return
	}
	if n, _ := result.RowsAffected(); n == 1 {
		g.store.notifyTerminal("media:" + l.id)
	}
}

// Read from Higgsfield only in the gateway, refreshing an expired CDN grant
// via the original job/account. Response bodies stay entirely out of SQLite.
func (g *gateway) fetchCompletedAsset(ctx context.Context, j Job, method, byteRange string) (*http.Response, error) {
	resp, _, err := g.fetchCompletedAssetJob(ctx, j, method, byteRange)
	return resp, err
}

// Keep refreshed URL and artifact provenance together for download validation.
func (g *gateway) fetchCompletedAssetJob(ctx context.Context, j Job, method, byteRange string) (*http.Response, Job, error) {
	resp, err := g.fetchAsset(ctx, method, j.ResultURL, byteRange)
	if err != nil {
		return nil, j, err
	}
	switch resp.StatusCode {
	case 401, 403, 404, 410:
		resp.Body.Close()
		if err := g.refresh(ctx, j); err != nil {
			return nil, j, err
		}
		j, err = g.store.Get(ctx, j.OwnerID, j.ID)
		if err != nil {
			return nil, j, err
		}
		resp, err = g.fetchAsset(ctx, method, j.ResultURL, byteRange)
		return resp, j, err
	}
	return resp, j, nil
}

func (g *gateway) copyMedia(ctx context.Context, j Job, profile mediaStorageProfile) (string, string, int64, string, error) {
	resp, j, err := g.fetchCompletedAssetJob(ctx, j, http.MethodGet, "")
	if err != nil {
		return "", "", 0, "无法从原账号下载媒体文件", err
	}
	defer resp.Body.Close()
	limit := int64(2 << 30)
	if j.Kind == "image" {
		limit = maxImageDownload
	}
	if resp.StatusCode != http.StatusOK || resp.ContentLength > limit {
		return "", "", 0, "上游媒体不可用或文件过大", errors.New("invalid media download")
	}
	dir := filepath.Join(g.store.mediaRoot, ".staging")
	if err = os.MkdirAll(dir, 0700); err != nil {
		return "", "", 0, "无法创建本地暂存目录", err
	}
	f, err := os.CreateTemp(dir, "transfer-*")
	if err != nil {
		return "", "", 0, "无法创建媒体暂存文件", err
	}
	defer os.Remove(f.Name())
	n, copyErr := io.Copy(f, io.LimitReader(resp.Body, limit+1))
	var header [512]byte
	headN, readErr := f.ReadAt(header[:], 0)
	if errors.Is(readErr, io.EOF) {
		readErr = nil
	}
	err = errors.Join(copyErr, readErr)
	if err != nil || n == 0 || n > limit || (resp.ContentLength > 0 && n != resp.ContentLength) {
		f.Close()
		return "", "", 0, "媒体下载不完整、超出限制或本地空间不足", errors.New("incomplete media")
	}
	ext := imageSuffix(header[:headN])
	mime := http.DetectContentType(header[:headN])
	if j.Kind == "image" {
		// A complete header alone is insufficient to publish an original for sharing.
		var typeErr error
		mime, typeErr = imageAssetType(io.NewSectionReader(f, 0, n))
		if typeErr != nil {
			ext = ""
		} else {
			ext = imageAssetExtension(mime)
		}
	} else {
		mime, _ = videoAssetMIME(header[:headN], j.MIMEType)
		ext = videoAssetExtension(mime)
	}
	if err = f.Close(); err != nil {
		return "", "", 0, "暂存媒体文件失败", err
	}
	if ext == "" {
		return "", "", 0, "上游返回的媒体文件格式无效", errors.New("invalid media format")
	}
	if profile.Backend == "s3" && mime == "image/svg+xml" {
		ext = ".download.svg"
	}
	key := jobMediaPrefix(j) + ext
	err = g.store.writeJobMedia(ctx, j, profile, key, func(upload context.Context) error {
		return putMedia(upload, profile, g.store.mediaRoot, key, f.Name(), mime)
	})
	if err != nil {
		return "", "", 0, "写入媒体存储失败，请检查存储空间、连接和凭据", err
	}
	if err = g.store.recordVideoMIME(ctx, j, mime); err != nil {
		return "", "", 0, "保存媒体格式失败", err
	}
	return key, mime, n, "", nil
}
