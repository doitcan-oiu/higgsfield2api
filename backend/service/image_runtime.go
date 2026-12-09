package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"higgsfield2api/backend/internal/errtext"
)

// Concurrent replays of a synchronous Images call share one terminal
// notification. Only the scheduler polls Higgsfield for the original job.
type jobWaiter struct {
	done    chan struct{}
	clients int
}

func (s *Store) watchJob(id string) (<-chan struct{}, func()) {
	s.waitMu.Lock()
	if s.waiting == nil {
		s.waiting = make(map[string]*jobWaiter)
	}
	w := s.waiting[id]
	if w == nil {
		w = &jobWaiter{done: make(chan struct{})}
		s.waiting[id] = w
	}
	w.clients++
	s.waitMu.Unlock()
	return w.done, func() {
		s.waitMu.Lock()
		defer s.waitMu.Unlock()
		w.clients--
		if w.clients == 0 && s.waiting[id] == w {
			delete(s.waiting, id)
		}
	}
}

func (s *Store) notifyTerminal(id string) {
	s.waitMu.Lock()
	defer s.waitMu.Unlock()
	if w := s.waiting[id]; w != nil {
		delete(s.waiting, id)
		close(w.done)
	}
}

// Admit before reserving: Close fences new submissions and waits for every
// admitted worker receipt before closing SQLite, including disconnected calls.
func (s *Store) beginImageSubmission() bool {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if s.closing {
		return false
	}
	s.submitters.Add(1)
	return true
}

func (g *gateway) generateImage(ctx context.Context, p project, payload imageInput, idem string) (Job, error) {
	if !g.store.beginImageSubmission() {
		return Job{}, &UpstreamError{Status: 503, Message: "The gateway is shutting down. Retry after restart."}
	}
	tiers := g.eligibleAccounts(p, payload.Model, mcpTrialImage(payload), payload.UnlimitedOnly)
	job := Job{Kind: "image", Model: payload.Model, Size: payload.responseSize(), ImageRequestedSize: payload.requestedSize()}
	j, fresh, err := g.reserveGeneration(ctx, p, job, payload, idem, tiers)
	if !fresh || err != nil {
		g.store.submitters.Done()
	}
	if err != nil {
		return Job{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if fresh {
		// If the HTTP connection closes during submission, keep the worker's
		// receipt for the scheduler and a later idempotent replay.
		result := make(chan error, 1)
		go func() {
			defer g.store.submitters.Done()
			result <- g.submitReserved(ctx, j, "/internal/images", tiers, payload.UnlimitedOnly, func(id string, trialOnly bool) any {
				return imageWorkerInput{imageInput: payload, TrialOnly: trialOnly, TrialPlan: tiers.trialPlan[id], ExpectedWorkspace: tiers.workspace[id]}
			})
		}()
		select {
		case err = <-result:
			if err != nil {
				return j, err
			}
		case <-ctx.Done():
			return j, ctx.Err()
		}
	}
	if j.Status == "completed" || j.Status == "failed" {
		return imageJobResult(j)
	}
	ready, release := g.store.watchJob(j.ID)
	defer release()
	// Subscribe before checking SQLite so a terminal update cannot be missed.
	j, err = g.store.Get(ctx, p.ID, j.ID)
	if err != nil {
		return j, err
	}
	if j.Status == "completed" || j.Status == "failed" {
		return imageJobResult(j)
	}
	select {
	case <-ctx.Done():
		return j, ctx.Err()
	case <-ready:
		j, err = g.store.Get(ctx, p.ID, j.ID)
		if err != nil {
			return j, err
		}
		return imageJobResult(j)
	}
}

func imageJobResult(j Job) (Job, error) {
	if j.Status == "completed" && j.ResultURL != "" {
		return j, nil
	}
	message := j.Error
	if message == "" {
		message = "No completed image was returned."
	}
	status := j.ErrorHTTPStatus
	if status == 0 {
		status = http.StatusBadGateway
	}
	return j, &UpstreamError{Status: status, Message: errtext.Public(message), Uncertain: strings.HasPrefix(message, submissionUnknown)}
}

func writeImageJobError(w http.ResponseWriter, err error) {
	var cooldown *accountCooldown
	var upstream *UpstreamError
	switch {
	case errors.As(err, &cooldown):
		w.Header().Set("Retry-After", fmt.Sprint(cooldown.retrySeconds()))
		apiError(w, 429, "upstream_rate_limited", err.Error())
	case errors.Is(err, ErrCapacity):
		w.Header().Set("Retry-After", "1")
		apiError(w, 429, "capacity_exceeded", "The configured generation capacity is full.")
	case errors.Is(err, errDeletedJobKey):
		writeDeletedJobConflict(w)
	case errors.Is(err, ErrConflict):
		apiError(w, 409, "idempotency_conflict", "This Idempotency-Key was already used for a different request.")
	case errors.Is(err, ErrNoReadyAccounts), errors.Is(err, errNoEligibleAccounts):
		code := "no_ready_accounts"
		if errors.Is(err, errNoEligibleAccounts) {
			code = "no_eligible_accounts"
		}
		apiError(w, 503, code, "No authorized workspace is available for this image request.")
	case errors.Is(err, context.DeadlineExceeded):
		apiError(w, 504, "generation_timeout", "Timed out waiting for the image. If you supplied an Idempotency-Key, reuse it to retrieve the original request.")
	case errors.Is(err, context.Canceled):
		apiError(w, 408, "request_canceled", "The request was canceled.")
	case errors.As(err, &upstream):
		writeUpstreamError(w, err)
	default:
		w.Header().Set("x-should-retry", "false")
		internalError(w, err)
	}
}
