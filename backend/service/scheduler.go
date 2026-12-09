package service

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"strings"
	"sync"
	"time"
)

// The due index starts with account_id and next_poll_ms. Each lookup reads
// only one due job, skipping at most this worker's bounded in-flight set.
func (s *Store) dueJob(ctx context.Context, account string, busy map[string]bool) (Job, int, error) {
	if err := checkCooldown(ctx, s.db, account); err != nil {
		return Job{}, 0, err
	}
	query := `SELECT ` + jobColumns + `,poll_failures FROM jobs
		WHERE account_id=? AND status IN ('queued','in_progress') AND upstream_id<>'' AND next_poll_ms<=?`
	args := []any{account, time.Now().UnixMilli()}
	if len(busy) > 0 {
		query += " AND id NOT IN (?" + strings.Repeat(",?", len(busy)-1) + ")"
		for id := range busy {
			args = append(args, id)
		}
	}
	query += " ORDER BY next_poll_ms, created_at, id LIMIT 1"
	var failures int
	j, err := scanJob(s.db.QueryRowContext(ctx, query, args...), &failures)
	return j, failures, err
}

func (s *Store) scheduleNext(ctx context.Context, j Job, failures int, interval time.Duration, upstreamErr error) error {
	delay := interval
	if upstreamErr != nil {
		failures = min(failures+1, 6)
		delay = min(max(interval, 5*time.Minute), interval*time.Duration(1<<failures))
		var rate *UpstreamError
		if errors.As(upstreamErr, &rate) && rate.Status == 429 {
			delay = max(delay, 30*time.Second)
		}
	} else {
		failures = 0
	}
	_, err := s.db.ExecContext(ctx, `UPDATE jobs SET next_poll_ms=?,poll_failures=?
		WHERE id=? AND status IN ('queued','in_progress') AND upstream_id<>''`,
		time.Now().Add(delay).UnixMilli(), failures, j.ID)
	return err
}

type pollResult struct {
	job      Job
	failures int
	err      error
}

func (g *gateway) poll(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	for index := 0; index < 2; index++ {
		wg.Add(1)
		go func(clean bool) { defer wg.Done(); g.archiveWorker(ctx, clean) }(index == 0)
	}
	if g.registry != nil {
		wg.Add(1)
		go func() { defer wg.Done(); g.watchReadiness(ctx) }()
		wg.Add(1)
		go func() { defer wg.Done(); g.resumeDeletions(ctx) }()
	}
	policy := defaultPolicy(g.cfg)
	loadPolicy := func() {
		p, err := g.store.Policy(ctx)
		if err == nil {
			policy = p
			return
		}
		if ctx.Err() == nil && !errors.Is(err, sql.ErrNoRows) {
			log.Printf("load poll settings: %v", err)
		}
	}
	loadPolicy()
	ids := g.accountIDs()

	busy := make(map[string]map[string]bool, len(ids))
	for _, id := range ids {
		busy[id] = map[string]bool{}
	}
	// An empty account needs no further DB reads while another account drains
	// its backlog. A fresh submission wakes the scheduler immediately.
	idleUntil := map[string]time.Time{}
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	done := make(chan pollResult, 128)
	running, cursor := 0, 0
	for ctx.Err() == nil {
		for skipped := 0; running < policy.PollParallelism && skipped < len(ids) && ctx.Err() == nil; {
			account := ids[cursor%len(ids)]
			cursor = (cursor + 1) % len(ids)
			skipped++
			if len(busy[account]) >= policy.PollPerAccount || time.Now().Before(idleUntil[account]) {
				continue
			}
			if g.registry != nil && g.cachedReadiness(account).Status != "ready" {
				continue
			}
			j, failures, err := g.store.dueJob(ctx, account, busy[account])
			if err != nil {
				var cooldown *accountCooldown
				if errors.As(err, &cooldown) {
					idleUntil[account] = cooldown.until
					continue
				}
				if ctx.Err() == nil && !errors.Is(err, sql.ErrNoRows) {
					log.Printf("find due jobs for %s: %v", account, err)
				}
				idleUntil[account] = time.Now().Add(450 * time.Millisecond)
				continue
			}
			skipped = 0
			running++
			busy[account][j.ID] = true
			wg.Add(1)
			go func() {
				defer wg.Done()
				// A slow or broken worker eventually releases its slot.
				request, cancel := context.WithTimeout(ctx, 125*time.Second)
				err := g.refresh(request, j)
				cancel()
				select {
				case done <- pollResult{j, failures, err}:
				case <-ctx.Done():
				}
			}()
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-g.store.newPoll:
			clear(idleUntil)
		case <-g.store.policyChanged:
			loadPolicy()
			ids = g.accountIDs()
			if g.registry != nil {
				signalScheduler(g.registry.probe)
			}
			for _, id := range ids {
				if busy[id] == nil {
					busy[id] = map[string]bool{}
				}
			}
			clear(idleUntil)
		case result := <-done:
			j := result.job
			delete(busy[j.AccountID], j.ID)
			running--
			if ctx.Err() != nil {
				return
			}
			if result.err != nil && result.failures == 0 {
				g.pollWarning(ctx, j, result.err)
			}
			if err := g.store.scheduleNext(ctx, j, result.failures, time.Duration(policy.PollSeconds)*time.Second, result.err); err != nil && ctx.Err() == nil {
				log.Printf("reschedule job %s: %v", j.ID, err)
				idleUntil[j.AccountID] = time.Now().Add(time.Second)
			}
		}
	}
}
