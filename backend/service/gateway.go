package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"higgsfield2api/backend/adminrepo"
	"higgsfield2api/backend/internal/errtext"
)

const submissionUnknown = "Submission outcome unknown"

type gateway struct {
	registry *accountRegistry
	events   *adminrepo.Repository
	cfg      config
	store    *Store
	workers  map[string]remote
	projects map[[32]byte]project
	media    *http.Client
}

func video(j Job) map[string]any {
	v := map[string]any{"object": "video", "id": j.ID, "model": j.Model, "size": j.Size, "seconds": j.Seconds,
		"created_at": j.CreatedAt, "status": j.Status, "progress": j.Progress, "error": nil}
	if j.CompletedAt > 0 {
		v["completed_at"] = j.CompletedAt
	}
	if j.Error != "" {
		code := "generation_failed"
		if strings.HasPrefix(j.Error, submissionUnknown) {
			code = "submission_unknown"
		}
		v["error"] = map[string]string{"code": code, "message": errtext.Public(j.Error)}
	}
	return v
}

func (g *gateway) handler() http.Handler {
	mux := http.NewServeMux()
	auth := func(f func(http.ResponseWriter, *http.Request, project)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			p, ok := g.projects[sha256.Sum256([]byte(bearer(r)))]
			if !ok {
				w.Header().Set("WWW-Authenticate", "Bearer")
				apiError(w, 401, "invalid_api_key", "Invalid gateway API key.")
				return
			}
			f(w, r, p)
		}
	}
	mux.HandleFunc("GET /v1/models", auth(g.models))
	mux.HandleFunc("GET /balance", auth(func(w http.ResponseWriter, r *http.Request, p project) {
		rows := map[string]json.RawMessage{}
		accounts, err := g.poolAccounts(r.Context(), p)
		if err != nil {
			internalError(w, err)
			return
		}
		for _, id := range accounts {
			var raw json.RawMessage
			worker, ok := g.worker(id)
			if !ok {
				// A dynamic account may be removed after the candidate snapshot.
				continue
			}
			if err := worker.call(r.Context(), "GET", "/internal/balance", nil, &raw); err != nil {
				writeUpstreamError(w, err)
				return
			}
			rows[id] = raw
		}
		writeJSON(w, 200, map[string]any{"accounts": rows})
	}))
	mux.HandleFunc("POST /v1/images/generations", auth(g.recordSubmission(g.createImage)))
	mux.HandleFunc("POST /v1/images/edits", auth(g.recordSubmission(g.editImage)))
	mux.HandleFunc("GET /v1/images/{id}/content", g.imageContent)
	mux.HandleFunc("GET /v1/media/{id}/content", g.sharedMediaContent)
	mux.HandleFunc("POST /v1/videos", auth(g.recordSubmission(g.create)))
	mux.HandleFunc("GET /v1/videos/{id}", auth(func(w http.ResponseWriter, r *http.Request, p project) {
		j, ok := g.find(w, r, p)
		if ok {
			g.writeVideo(w, r, j)
		}
	}))
	mux.HandleFunc("GET /v1/videos/{id}/content", auth(g.content))
	return mux
}

func (g *gateway) find(w http.ResponseWriter, r *http.Request, p project) (Job, bool) {
	j, err := g.store.Get(r.Context(), p.ID, r.PathValue("id"))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && j.Kind != "video") {
		apiError(w, 404, "video_not_found", "Video not found.")
		return j, false
	}
	if err != nil {
		internalError(w, err)
		return j, false
	}
	return j, true
}

func internalError(w http.ResponseWriter, err error) {
	log.Printf("storage: %v", err)
	apiError(w, 500, "internal_error", "Could not persist or retrieve the generation job.")
}

func writeUpstreamError(w http.ResponseWriter, err error) {
	var e *UpstreamError
	if errors.As(err, &e) {
		code := "upstream_error"
		if e.Uncertain {
			code = "submission_unknown"
			w.Header().Set("x-should-retry", "false")
		} else if e.UnlimitedRejected {
			code = "unlimited_unavailable"
			w.Header().Set("x-should-retry", "false")
		}
		if e.Status == 429 {
			w.Header().Set("Retry-After", "30")
		}
		apiError(w, e.Status, code, e.Message)
		return
	}
	apiError(w, 502, "upstream_error", "The account worker could not complete the request.")
}

func (g *gateway) create(w http.ResponseWriter, r *http.Request, p project) {
	strict, err := unlimitedOnly(r.Header)
	if err != nil {
		apiError(w, 400, "invalid_billing_mode", err.Error())
		return
	}
	payload, err := readInput(w, r)
	if err != nil {
		apiError(w, 400, "invalid_request", err.Error())
		return
	}
	payload.UnlimitedOnly = strict
	idem := r.Header.Get("Idempotency-Key")
	if len(idem) > 200 || strings.ContainsAny(idem, "\r\n") {
		apiError(w, 400, "invalid_request", "Invalid Idempotency-Key.")
		return
	}
	// Before retirement, omitting the model and explicitly requesting 1.5
	// produced the same idempotency digest. Resolve either historical intent
	// before applying today's default or rejecting a new retired-model request.
	if idem != "" && (payload.Model == "" || payload.Model == retiredVideoModel) {
		stored, err := g.store.replayRetiredVideo(r.Context(), p.ID, idem, payload)
		switch {
		case err == nil:
			w.Header().Set("Location", "/v1/videos/"+stored.ID)
			g.writeVideo(w, r, stored)
			return
		case errors.Is(err, errDeletedJobKey):
			writeDeletedJobConflict(w)
			return
		case errors.Is(err, ErrConflict):
			apiError(w, 409, "idempotency_conflict", "The key is already bound to another request.")
			return
		case !errors.Is(err, sql.ErrNoRows):
			internalError(w, err)
			return
		}
	}
	if err := payload.validateVideoRequest(); err != nil {
		apiError(w, 400, "invalid_request", err.Error())
		return
	}
	tiers := g.generationAccounts(p, payload)
	var draft *Job
	if payload.DraftJobID != "" {
		draft, err = g.resolveDraft(r.Context(), p, payload, &tiers)
		if err != nil {
			writeUpstreamError(w, err)
			return
		}
	}
	job, err := describeVideo(payload, draft)
	if err != nil {
		apiError(w, 400, "invalid_request", err.Error())
		return
	}
	if job.IsDraft && tiers.workspace == nil {
		tiers.workspace = make(map[string]string)
	}
	j, fresh, err := g.reserveGeneration(r.Context(), p, job, payload, idem, tiers)
	if strict && g.rejectUnavailableUnlimited(w, r, payload.Model, err) {
		return
	}
	var cooldown *accountCooldown
	switch {
	case errors.As(err, &cooldown):
		w.Header().Set("Retry-After", fmt.Sprint(cooldown.retrySeconds()))
		apiError(w, 429, "upstream_rate_limited", cooldown.Error())
		return
	case errors.Is(err, ErrNoReadyAccounts):
		apiError(w, 503, "no_ready_accounts", "账号池尚无可用账号，请完成账号授权并选择计费工作区")
		return
	case errors.Is(err, errNoEligibleAccounts):
		apiError(w, 503, "no_eligible_accounts", "没有可处理此模型、尺寸和时长的有效 MCP 试用或订阅工作区。")
		return
	case errors.Is(err, ErrCapacity):
		retry := g.cfg.PollSeconds
		if current, readErr := g.store.Policy(r.Context()); readErr == nil {
			retry = current.PollSeconds
		}
		w.Header().Set("Retry-After", fmt.Sprint(retry))
		apiError(w, 429, "capacity_exceeded", "The configured generation capacity is full.")
		return
	case errors.Is(err, errDeletedJobKey):
		writeDeletedJobConflict(w)
		return
	case errors.Is(err, ErrConflict):
		apiError(w, 409, "idempotency_conflict", "The key is already bound to another request.")
		return
	case err != nil:
		internalError(w, err)
		return
	}
	w.Header().Set("Location", "/v1/videos/"+j.ID)
	if !fresh {
		g.writeVideo(w, r, j)
		return
	}
	w.Header().Set("X-Request-ID", j.ID)
	err = g.submitReserved(r.Context(), j, "/internal/jobs", tiers, strict, func(id string, trialOnly bool) any {
		request := workerInput{input: payload, TrialOnly: trialOnly, TrialPlan: tiers.trialPlan[id], ExpectedWorkspace: tiers.workspace[id]}
		if draft != nil {
			request.DraftUpstreamID = draft.UpstreamID
		}
		return request
	})
	if err != nil {
		var e *UpstreamError
		if !errors.As(err, &e) {
			internalError(w, err)
			return
		}
		if e.Uncertain {
			// Preserve the historical video response on ambiguous acceptance.
			getCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			stored, dbErr := g.store.Get(getCtx, p.ID, j.ID)
			if dbErr != nil {
				internalError(w, dbErr)
				return
			}
			g.writeVideo(w, r, stored)
			return
		}
		writeUpstreamError(w, e)
		return
	}
	g.writeVideo(w, r, j)
}

func generationDigest(payload any) (string, error) {
	hash := sha256.New()
	if err := json.NewEncoder(hash).Encode(payload); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func (s *Store) replayRetiredVideo(ctx context.Context, owner, idem string, payload input) (Job, error) {
	if err := checkDeletedJobKey(ctx, s.db, owner, idem); err != nil {
		return Job{}, err
	}
	var previous string
	row := s.db.QueryRowContext(ctx, "SELECT "+jobColumns+",request_digest FROM jobs WHERE owner_id=? AND idem_key=? AND kind='video' AND model=?", owner, idem, retiredVideoModel)
	j, err := scanJob(row, &previous)
	if err != nil {
		return Job{}, err
	}
	payload.Model = retiredVideoModel
	if payload.Size == "" {
		payload.Size = "1280x720"
	}
	if payload.Seconds == "" {
		payload.Seconds = "4"
	}
	digest, err := generationDigest(payload)
	if err != nil {
		return Job{}, err
	}
	if digest != previous {
		return Job{}, ErrConflict
	}
	return j, nil
}

func (g *gateway) reserveGeneration(ctx context.Context, p project, j Job, payload any, idem string, tiers accountTiers) (Job, bool, error) {
	digest, err := generationDigest(payload)
	if err != nil {
		return Job{}, false, err
	}
	var salt [16]byte
	if _, err := rand.Read(salt[:]); err != nil {
		return Job{}, false, err
	}
	j.OwnerID = p.ID
	prefix := "video_"
	if j.Kind == "image" {
		prefix = "img_"
	}
	j.ID = prefix + hex.EncodeToString(salt[:])
	return g.store.reserveTiered(ctx, j, idem, digest, tiers, g.cfg.PerAccount, g.cfg.Global)
}

// A confirmed rejection of the free-only attempt is the only submission
// outcome that can move an existing reservation to a different workspace.
func (g *gateway) submitReserved(parent context.Context, j Job, path string, tiers accountTiers, unlimitedOnly bool, dispatch func(string, bool) any) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 130*time.Second)
	defer cancel()
	// Keep the original lists intact for concurrent readers and dispatch metadata.
	tiers.trial = slices.Clone(tiers.trial)
	tiers.regular = slices.Clone(tiers.regular)
	for {
		free := slices.Contains(tiers.trial, j.AccountID)
		if err := g.bindDraftWorkspace(ctx, j, tiers); err != nil {
			return g.finishSubmissionFailure(j, err, false)
		}
		receipt, err := g.submitToWorker(ctx, j.AccountID, path, dispatch(j.AccountID, unlimitedOnly || free))
		if err == nil {
			save, done := context.WithTimeout(context.Background(), 5*time.Second)
			defer done()
			return g.store.Submitted(save, j.OwnerID, j.ID, receipt)
		}
		var e *UpstreamError
		errors.As(err, &e)
		rateLimited := e != nil && e.Status == http.StatusTooManyRequests
		if !unlimitedOnly && free && e != nil && e.Status == http.StatusForbidden && e.UnlimitedRejected && !e.Uncertain && ctx.Err() == nil {
			tried := func(id string) bool { return id == j.AccountID }
			tiers.trial = slices.DeleteFunc(tiers.trial, tried)
			tiers.regular = slices.DeleteFunc(tiers.regular, tried)
			if len(tiers.trial)+len(tiers.regular) > 0 {
				next, moveErr := g.store.reassignUnsubmitted(ctx, j, tiers, g.cfg.PerAccount, g.cfg.Global)
				if moveErr == nil {
					j = next
					continue
				}
				var cooling *accountCooldown
				switch {
				case errors.Is(moveErr, ErrCapacity):
					err = &UpstreamError{Status: 429, Message: "试用请求未扣积分，其他候选账号的并发已满。", BeforeGeneration: true}
				case errors.As(moveErr, &cooling):
					err = &UpstreamError{Status: 429, Message: cooling.Error(), BeforeGeneration: true}
				case errors.Is(moveErr, ErrNoReadyAccounts), errors.Is(moveErr, errNoEligibleAccounts):
					// Preserve the provider's original free-only rejection.
				default:
					log.Printf("job %s: could not move the rejected trial reservation: %v", j.ID, moveErr)
					err = &UpstreamError{Status: 503, Message: "试用请求未扣积分，网关无法将任务分配给其他账号。", BeforeGeneration: true}
				}
			}
		}
		return g.finishSubmissionFailure(j, err, rateLimited)
	}
}

func (g *gateway) submitToWorker(ctx context.Context, account, path string, dispatch any) (string, error) {
	var result struct {
		ID string `json:"id"`
	}
	worker, ok := g.worker(account)
	if !ok {
		return "", &UpstreamError{Status: 503, Message: "The reserved account worker is unavailable.", BeforeGeneration: true}
	}
	if err := worker.call(ctx, "POST", path, dispatch, &result); err != nil {
		return "", err
	}
	if !upstreamJobID.MatchString(result.ID) {
		return "", &UpstreamError{Status: 502, Message: "No valid upstream job ID.", Uncertain: true}
	}
	return result.ID, nil
}

func (g *gateway) finishSubmissionFailure(j Job, err error, rateLimited bool) error {
	save, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	var upstream *UpstreamError
	if !errors.As(err, &upstream) {
		upstream = &UpstreamError{Status: 502, Message: "Submission could not be confirmed.", Uncertain: true}
	}
	failure := *upstream
	if failure.Uncertain {
		failure.Message = submissionUnknown + ". " + failure.Message + " Check this account’s generation history before submitting again."
	}
	if rateLimited {
		if err := g.store.coolAccount(save, j.AccountID); err != nil {
			return err
		}
	}
	if err := g.store.failWithStatus(save, j.OwnerID, j.ID, failure.Message, failure.Status, (failure.BeforeGeneration || failure.UnlimitedRejected) && !failure.Uncertain); err != nil {
		return err
	}
	return &failure
}

func (g *gateway) refresh(ctx context.Context, j Job) error {
	worker, ok := g.worker(j.AccountID)
	if !ok {
		return errors.New("original worker missing from configuration")
	}
	// This also guards user-triggered refreshes of an expired download URL.
	if err := checkCooldown(ctx, g.store.db, j.AccountID); err != nil {
		return err
	}
	state, err := worker.status(ctx, j.UpstreamID)
	var failure *UpstreamError
	if errors.As(err, &failure) && failure.Status == 429 {
		if dbErr := g.store.coolAccount(ctx, j.AccountID); dbErr != nil {
			return dbErr
		}
	}
	if errors.As(err, &failure) && (failure.Status == 404 || failure.Status == 410) {
		return g.store.Update(ctx, j.OwnerID, j.ID, JobState{Status: "failed", Error: "The original workspace no longer has this job."})
	}
	if err != nil {
		return err
	}
	g.fillVideoOutput(ctx, j, &state)
	return g.store.Update(ctx, j.OwnerID, j.ID, state)
}
