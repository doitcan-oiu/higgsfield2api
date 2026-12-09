package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

func jobMediaPrefix(j Job) string {
	return fmt.Sprintf("%s/%x", j.Kind, sha256.Sum256([]byte(j.OwnerID+"\x00"+j.ID)))
}

// Record the destination before publishing, including writes that later fail
// or are interrupted before their archive row can be marked ready. Both this
// admission and marking a job for deletion use SQLite write transactions.
func (s *Store) writeJobMedia(parent context.Context, j Job, p mediaStorageProfile, key string, publish func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(parent, 25*time.Minute)
	defer cancel()
	deadline, _ := ctx.Deadline()
	var salt [16]byte
	if _, err := rand.Read(salt[:]); err != nil {
		return err
	}
	token := hex.EncodeToString(salt[:])
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `INSERT INTO job_media_writers(token,job_id,expires_at)
		SELECT ?,id,? FROM jobs WHERE id=? AND owner_id=? AND status='completed'
			AND NOT EXISTS(SELECT 1 FROM job_deletions WHERE job_id=jobs.id)`,
		token, deadline.Add(time.Minute).Unix(), j.ID, j.OwnerID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errJobMediaBusy
	}
	if p.Backend == "local" && p.ID == 0 {
		p.ID = 1 // The built-in local profile.
	}
	_, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO job_media_objects(job_id,profile_id,object_key) VALUES(?,?,?)", j.ID, p.ID, key)
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	defer func() {
		release, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_, _ = s.db.ExecContext(release, "DELETE FROM job_media_writers WHERE token=?", token)
	}()
	return publish(ctx)
}

func originalMediaKeys(j Job) []string {
	var extensions []string
	switch j.Kind {
	case "image":
		extensions = []string{".png", ".jpg", ".webp", ".gif", ".svg", ".download.svg"}
	case "video":
		extensions = []string{".mp4", ".webm", ".mov", ".exr.zip"}
	}
	prefix := jobMediaPrefix(j)
	keys := make([]string, len(extensions))
	for i, ext := range extensions {
		keys[i] = prefix + ext
	}
	return keys
}

// Before individual variants were indexed, PNG had one representation and
// JPEG accepted quality 0 through 100. Size is immutable on an image job.
func imageVariantKeys(original, size string) []string {
	png, _ := imageVariantKey(original, size, imageOutput{format: "png", compression: 100})
	keys := []string{png}
	for quality := 0; quality <= 100; quality++ {
		key, _ := imageVariantKey(original, size, imageOutput{format: "jpeg", compression: quality})
		keys = append(keys, key)
	}
	return keys
}

// The caller keeps the deletion marker, job and destination records until all
// object stores acknowledge removal; replaying after a partial delete is safe.
func (g *gateway) deleteJobMedia(ctx context.Context, j Job) error {
	var marked, busy bool
	err := g.store.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM job_deletions d JOIN jobs j ON j.id=d.job_id WHERE j.id=? AND j.owner_id=?),
		EXISTS(SELECT 1 FROM job_media_writers WHERE job_id=? AND expires_at>unixepoch())
		OR EXISTS(SELECT 1 FROM media_archives WHERE job_id=? AND lease<>'' AND due_at>unixepoch())`,
		j.ID, j.OwnerID, j.ID, j.ID).Scan(&marked, &busy)
	if err != nil {
		return err
	}
	if !marked || busy {
		return errJobMediaBusy
	}
	keys := make(map[int64]map[string]bool)
	add := func(profile int64, key string) {
		if keys[profile] == nil {
			keys[profile] = map[string]bool{}
		}
		keys[profile][key] = true
	}
	rows, err := g.store.db.QueryContext(ctx, "SELECT profile_id,object_key FROM job_media_objects WHERE job_id=?", j.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var profile int64
		var key string
		if err := rows.Scan(&profile, &key); err != nil {
			return err
		}
		add(profile, key)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	originals := originalMediaKeys(j)
	owned := make(map[string]bool, len(originals))
	for _, key := range originals {
		owned[key] = true
		if j.Kind == "image" {
			for _, variant := range imageVariantKeys(key, j.Size) {
				owned[variant] = true
			}
		}
	}
	a, err := g.store.readArchive(ctx, j.ID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return err
	case a.key == "":
		// Older copies could publish and crash before saving the detected
		// extension. Only this job's deterministic original names are possible.
		for _, key := range originals {
			add(a.profileID, key)
		}
	case !slices.Contains(originals, a.key):
		return errors.New("archive object key does not belong to the job")
	default:
		if !keys[a.profileID][a.key] && a.Backend == "s3" && j.Kind == "image" {
			for _, key := range imageVariantKeys(a.key, j.Size) {
				add(a.profileID, key)
			}
		}
		add(a.profileID, a.key)
	}
	for id, objects := range keys {
		for key := range objects {
			if !owned[key] {
				return errors.New("recorded media object does not belong to the job")
			}
		}
		profile, err := g.store.mediaStorageProfile(ctx, id)
		if err != nil {
			return err
		}
		if err := deleteMediaObjects(ctx, profile, g.store.mediaRoot, objects); err != nil {
			return err
		}
	}
	return nil
}

func deleteMediaObjects(ctx context.Context, p mediaStorageProfile, localRoot string, keys map[string]bool) error {
	for key := range keys {
		if _, err := mediaKeyType(key); err != nil {
			return err
		}
	}
	switch p.Backend {
	case "local":
		root, err := os.OpenRoot(localRoot)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		defer root.Close()
		for key := range keys {
			if err := ctx.Err(); err != nil {
				return err
			}
			info, err := root.Lstat(key)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return errors.New("archive object is not a regular file")
			}
			if err := root.Remove(key); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			if err := syncMediaDir(root, path.Dir(key)); err != nil {
				return err
			}
		}
		return nil
	case "s3":
		objects := make([]types.ObjectIdentifier, 0, len(keys))
		for key := range keys {
			objects = append(objects, types.ObjectIdentifier{Key: aws.String(key)})
		}
		client := mediaS3Client(p)
		for batch := range slices.Chunk(objects, 1000) {
			out, err := client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
				Bucket: aws.String(p.Bucket), Delete: &types.Delete{Objects: batch, Quiet: aws.Bool(true)},
			})
			if err != nil {
				return mediaObjectError(ctx, err)
			}
			for _, failure := range out.Errors {
				if aws.ToString(failure.Code) != "NoSuchKey" {
					return errors.New("object storage could not delete one or more media files")
				}
			}
		}
		return nil
	default:
		return errors.New("unsupported media storage backend")
	}
}
