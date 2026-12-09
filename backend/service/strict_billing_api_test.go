package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"higgsfield2api/backend/adminrepo"
)

const strictVideoBody = `{"model":"seedance_2_5","size":"854x480","seconds":4,"prompt":"harbour"}`
const strictImageBody = `{"model":"gpt-image-2","quality":"medium","prompt":"harbour","response_format":"url"}`

func setStrictBillingPool(s *videoSystem, includeAllowance bool) {
	credits, unavailable := 1200.0, false
	accountA := accountInfo{Status: "ready", Plan: "Ultra", WorkspaceID: "ws-a", Credits: &credits, MCPUnlimAvailable: &unavailable}
	accountB := accountInfo{Status: "ready", Plan: "Plus", WorkspaceID: "ws-b", Credits: &credits}
	if includeAllowance {
		accountB.MCPTrial = true
		accountB.MCPUnlimAvailable = &includeAllowance
	}
	s.g.registry = &accountRegistry{cache: map[string]readinessCache{
		"a": {info: accountA}, "b": {info: accountB},
	}}
	s.g.projects[sha256.Sum256([]byte("pool-key"))] = project{ID: "pool", Accounts: []string{"a", "b"}}
	s.g.projects[sha256.Sum256([]byte("pool-a-key"))] = project{ID: "pool", Accounts: []string{"a"}}
	s.g.projects[sha256.Sum256([]byte("pool-b-key"))] = project{ID: "pool", Accounts: []string{"b"}}
	s.g.projects[sha256.Sum256([]byte("empty-pool-key"))] = project{ID: "pool"}
}

func strictBillingHeaders(key string) http.Header {
	return http.Header{
		"Content-Type": {"application/json"}, "Idempotency-Key": {key},
		"X-Higgsfield-Billing-Mode": {"unlimited"},
	}
}

func assertBillingErrorCode(t *testing.T, r recordedResponse, code string) {
	t.Helper()
	var result struct{ Error struct{ Code string } }
	if err := json.Unmarshal(r.body, &result); err != nil || result.Error.Code != code {
		t.Fatalf("wanted error %q, received %s (%v)", code, r.body, err)
	}
}

func assertBillingError(t *testing.T, r recordedResponse, code string) {
	t.Helper()
	assertBillingErrorCode(t, r, code)
	if r.header.Get("Location") != "" || r.header.Get("X-Request-ID") != "" {
		t.Fatalf("rejection returned a job reference: %v", r.header)
	}
}

func TestStrictBillingPoolRejectsImageAndVideoBeforeDispatch(t *testing.T) {
	s := newVideoSystem(t)
	setStrictBillingPool(s, false)
	ctx := context.Background()
	events, err := adminrepo.Open(ctx, s.g.store.db)
	if err != nil {
		t.Fatal(err)
	}
	s.g.events = events
	var workerCalls atomic.Int32
	for id, worker := range s.g.workers {
		worker.client = &http.Client{Transport: mediaTransport(func(*http.Request) (*http.Response, error) {
			workerCalls.Add(1)
			return nil, io.ErrUnexpectedEOF
		})}
		s.g.workers[id] = worker
	}
	for _, tc := range []struct{ path, body, key string }{
		{"/v1/images/generations", `{"model":"gpt-image-2","quality":"high","prompt":"harbour"}`, "empty-pool-key"},
		{"/v1/videos", strictVideoBody, "empty-pool-key"},
	} {
		r := s.request("POST", tc.path, tc.key, strictBillingHeaders(tc.path), strings.NewReader(tc.body), 403)
		assertBillingError(t, r, "unlimited_unavailable")
		if r.header.Get("x-should-retry") != "false" {
			t.Fatalf("%s: expected non-retryable billing rejection", tc.path)
		}
	}
	var jobs int
	if err := s.g.store.db.QueryRowContext(ctx, "SELECT count(*) FROM jobs").Scan(&jobs); err != nil {
		t.Fatal(err)
	}
	if jobs != 0 || workerCalls.Load() != 0 {
		t.Fatalf("refused requests produced %d jobs and %d worker calls", jobs, workerCalls.Load())
	}
	page, err := events.Events(ctx, adminrepo.Filters{Page: 1, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 2 || len(page.Items) != 2 {
		t.Fatalf("expected two rejection events, found %+v", page)
	}
	for _, event := range page.Items {
		if event.Event != "generation.unlimited_unavailable" || event.JobID != "" || event.AccountID != "" || event.CreditsUsed == nil || *event.CreditsUsed != 0 {
			t.Fatalf("incorrect billing or assignment on rejection: %+v", event)
		}
	}
}

func TestStrictBillingPoolRecordsUpstreamUnlimitedRejections(t *testing.T) {
	s := newVideoSystem(t)
	setStrictBillingPool(s, false)
	ctx := context.Background()
	events, err := adminrepo.Open(ctx, s.g.store.db)
	if err != nil {
		t.Fatal(err)
	}
	s.g.events = events
	var calls atomic.Int32
	for id, worker := range s.g.workers {
		worker.client = &http.Client{Transport: mediaTransport(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			var dispatch struct {
				UnlimitedOnly     bool   `json:"unlimited_only"`
				ExpectedWorkspace string `json:"expected_workspace"`
			}
			account := req.Header.Get("X-Worker-ID")
			if err := json.NewDecoder(req.Body).Decode(&dispatch); err != nil || !dispatch.UnlimitedOnly || dispatch.ExpectedWorkspace != "ws-"+account {
				t.Errorf("failed to pin strict intent to worker %s: %+v (%v)", account, dispatch, err)
			}
			response := `{"Status":403,"Message":"Unlimited unavailable for this workspace","unlimited_rejected":true}`
			return &http.Response{StatusCode: http.StatusForbidden, Body: io.NopCloser(strings.NewReader(response))}, nil
		})}
		s.g.workers[id] = worker
	}
	// Account a has an explicit cached denial. Account b has no cached verdict.
	for _, tc := range []struct{ path, body, key string }{
		{"/v1/videos", strictVideoBody, "pool-a-key"}, {"/v1/images/generations", `{"model":"gpt-image-2","quality":"high","prompt":"harbour","response_format":"url"}`, "pool-b-key"},
	} {
		r := s.request("POST", tc.path, tc.key, strictBillingHeaders(tc.path), strings.NewReader(tc.body), 403)
		assertBillingErrorCode(t, r, "unlimited_unavailable")
	}
	if calls.Load() != 2 {
		t.Fatalf("expected one strict worker call per request, got %d", calls.Load())
	}
	list, err := events.Jobs(ctx, adminrepo.Filters{Page: 1, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if list.Total != 2 || len(list.Items) != 2 {
		t.Fatalf("expected two recorded attempts, found %+v", list)
	}
	wantFailed := map[string]string{}
	for _, job := range list.Items {
		if job.Status != "failed" || job.CreditsUsed == nil || *job.CreditsUsed != 0 {
			t.Fatalf("refused job was not recorded with zero cost: %+v", job)
		}
		wantFailed[job.ID] = job.AccountID
	}
	logs, err := events.Events(ctx, adminrepo.Filters{Page: 1, Limit: 10, Search: "job.failed"})
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range logs.Items {
		account, expected := wantFailed[event.JobID]
		if !expected || account != event.AccountID || event.Event != "job.failed" || event.CreditsUsed == nil || *event.CreditsUsed != 0 {
			t.Fatalf("incorrect event for strict failure: %+v", event)
		}
		delete(wantFailed, event.JobID)
	}
	if len(wantFailed) > 0 {
		t.Fatalf("missing zero-cost failure events for %v", wantFailed)
	}
}

func TestStrictBillingVideoCannotReplayPaidJob(t *testing.T) {
	s := newVideoSystem(t)
	setStrictBillingPool(s, false)
	paid := s.postJSON("pool-key", "same-key", strictVideoBody, 200)
	if !strings.HasPrefix(paid.header.Get("Location"), "/v1/videos/video_") {
		t.Fatalf("expected a paid video reservation, got %s", paid.body)
	}
	r := s.request("POST", "/v1/videos", "pool-key", strictBillingHeaders("same-key"), strings.NewReader(strictVideoBody), 409)
	assertBillingError(t, r, "idempotency_conflict")
	paidAgain := s.postJSON("pool-key", "same-key", strictVideoBody, 200)
	if paidAgain.header.Get("Location") != paid.header.Get("Location") {
		t.Fatal("ordinary replay lost its original paid reservation")
	}
	for id, engine := range s.engines {
		engine.mu.Lock()
		want := 0
		if id == "a" {
			want = 1
		}
		if len(engine.requests) != want {
			t.Errorf("expected %d submissions for %q, found %d", want, id, len(engine.requests))
		}
		engine.mu.Unlock()
	}
}

func TestStrictBillingImageCannotReplayPaidJob(t *testing.T) {
	s := newImageGatewayFixture(t)
	headers := strictBillingHeaders("same-image")
	paidHeaders := headers.Clone()
	paidHeaders.Del("X-Higgsfield-Billing-Mode")
	paid := s.request("POST", "/v1/images/generations", "owner-key", paidHeaders, strings.NewReader(strictImageBody), 200)
	if !bytes.Contains(paid.body, []byte(`"url"`)) {
		t.Fatal("missing paid image result")
	}
	r := s.request("POST", "/v1/images/generations", "owner-key", headers, strings.NewReader(strictImageBody), 409)
	assertBillingError(t, r, "idempotency_conflict")
	if count := s.submissions.Load(); count != 1 {
		t.Fatalf("replay changed total submissions to %d", count)
	}
}

func TestStrictBillingVideoPrefersConfirmedWorkspace(t *testing.T) {
	s := newVideoSystem(t)
	setStrictBillingPool(s, true)
	headers := strictBillingHeaders("verified")
	first := s.request("POST", "/v1/videos", "pool-key", headers, strings.NewReader(strictVideoBody), 200)
	replay := s.request("POST", "/v1/videos", "pool-key", headers, strings.NewReader(strictVideoBody), 200)
	if path := first.header.Get("Location"); !strings.HasPrefix(path, "/v1/videos/video_") || replay.header.Get("Location") != path {
		t.Fatal("strict replay did not retain its reservation")
	}
	for id, engine := range s.engines {
		engine.mu.Lock()
		defer engine.mu.Unlock()
		if id == "a" {
			if len(engine.requests) != 0 {
				t.Error("paid account received a strict dispatch")
			}
			continue
		}
		if len(engine.requests) != 1 {
			t.Fatalf("expected exactly one generation on the eligible account, got %d", len(engine.requests))
		}
		r := engine.requests[0]
		if !r.UnlimitedOnly || !r.TrialOnly || r.ExpectedWorkspace != "ws-b" {
			t.Fatalf("worker did not receive the verified billing intent: %+v", r)
		}
	}
}
