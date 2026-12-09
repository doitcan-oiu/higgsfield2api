//go:build linux

package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

type poolRemoval struct {
	done chan struct{}
	err  error
}

// remove unpublishes the account and fences all future registrations before
// touching any processes or files. The pending row makes a crash at any
// subsequent step recoverable. A replay waits on the same cleanup operation.
func (p *processPool) remove(ctx context.Context, id string) error {
	hash := sha256.Sum256([]byte(id))
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return errors.New("pool closing")
	}
	n, pending, err := p.fenceRemoval(ctx, id, hash[:])
	if err != nil || !pending {
		p.mu.Unlock()
		return err
	}
	var childDone <-chan struct{}
	if c := p.children[id]; c != nil {
		p.stopLocked(c)
		childDone = c.done
	}
	op := p.startRemovalLocked(n, childDone)
	p.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-op.done:
		return op.err
	}
}

func (p *processPool) fenceRemoval(ctx context.Context, id string, hash []byte) (int, bool, error) {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `INSERT INTO retired_accounts(id_hash,ordinal,pending)
		SELECT ?,ordinal,ordinal IS NOT NULL FROM (SELECT (SELECT ordinal FROM accounts WHERE id=?) ordinal)
		WHERE 1 ON CONFLICT(id_hash) DO NOTHING`, hash, id)
	if err != nil {
		return 0, false, err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM accounts WHERE id=?", id)
	if err != nil {
		return 0, false, err
	}
	var n sql.NullInt64
	var pending bool
	if err = tx.QueryRowContext(ctx, "SELECT ordinal,pending FROM retired_accounts WHERE id_hash=?", hash).Scan(&n, &pending); err != nil {
		return 0, false, err
	}
	if pending && (!n.Valid || n.Int64 < 1 || n.Int64 > poolLastOrdinal) {
		return 0, false, errors.New("invalid retired ordinal")
	}
	return int(n.Int64), pending, tx.Commit()
}

func (p *processPool) startRemovalLocked(n int, childDone <-chan struct{}) *poolRemoval {
	if current := p.removing[n]; current != nil {
		return current
	}
	op := &poolRemoval{done: make(chan struct{})}
	p.removing[n] = op
	p.removeWG.Add(1)
	go func() {
		defer p.removeWG.Done()
		if childDone != nil {
			<-childDone
		}
		// Decouple accepted deletion from the administrator's browser.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		op.err = p.erase(ctx, n)
		if op.err == nil {
			_, op.err = p.db.ExecContext(ctx, "UPDATE retired_accounts SET pending=0 WHERE ordinal=?", n)
		}
		p.mu.Lock()
		delete(p.removing, n)
		close(op.done)
		p.mu.Unlock()
	}()
	return op
}

// resumeRemovals is called before serving and periodically thereafter.
// After a restart no prior pool child remains: they receive Pdeathsig and
// Docker stops the container's processes together. During normal operation,
// startRemovalLocked already tracks the child-group termination barrier.
func (p *processPool) resumeRemovals() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	rows, err := p.db.Query("SELECT ordinal FROM retired_accounts WHERE pending=1 ORDER BY ordinal LIMIT 32")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var n int
		if err := rows.Scan(&n); err != nil {
			return err
		}
		if n < 1 || n > poolLastOrdinal {
			return errors.New("invalid pending ordinal")
		}
		p.startRemovalLocked(n, nil)
	}
	return rows.Err()
}

func (p *processPool) erase(ctx context.Context, n int) error {
	home := p.home(n)
	st, err := os.Lstat(home)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return os.Remove(home)
	} // unlink the entry, never follow a symlink
	owner := st.Sys().(*syscall.Stat_t)
	uid := uint32(poolFirstUID + n - 1)
	if owner.Uid == 0 {
		return os.Remove(home)
	} // interrupted initial provision, still empty
	if owner.Uid != uid || owner.Gid != uid {
		return errors.New("unexpected retiring home owner")
	}
	cmd := exec.CommandContext(ctx, p.exe, "pool-child")
	cmd.Env = []string{"H2_POOL_CHILD=1", "H2_POOL_PURGE=1", "ACCOUNT_HOME=" + home}
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL, Credential: &syscall.Credential{Uid: uid, Gid: uid, Groups: []uint32{}}}
	if err := cmd.Run(); err != nil {
		return errors.New("could not clear the retiring account's private home")
	}
	// The parent of the now-empty home is root-owned. The supervisor only
	// unlinks this top-level directory, never recurses through user files.
	return os.Remove(home)
}

// Run only under the original UID after its worker has exited.
// WalkDir and RemoveAll do not follow symlinks. Restoring owner permissions
// on directories allows removal of 0700, read-only and mode-000 subtrees
// without granting the supervisor DAC_OVERRIDE or FOWNER.
func purgePoolHome() error {
	home := os.Getenv("ACCOUNT_HOME")
	if !filepath.IsAbs(home) || filepath.Clean(home) != home || home == "/" {
		return errors.New("invalid purge home")
	}
	st, err := os.Lstat(home)
	if err != nil {
		return err
	}
	if !st.IsDir() || int(st.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		return errors.New("purge principal does not own this home")
	}
	if err := filepath.WalkDir(home, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Type()&os.ModeSymlink == 0 {
			return os.Chmod(path, 0700)
		}
		return nil
	}); err != nil {
		return err
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(home, e.Name())); err != nil {
			return err
		}
	}
	return nil
}
