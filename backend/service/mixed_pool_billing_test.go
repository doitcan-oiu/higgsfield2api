package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"higgsfield2api/backend/adminrepo"
)

// The public HTTP and SQLite paths are real. Only account workers are simulated.
type mixedAttempt struct {
	account string
	free    bool
}

type mixedPoolCase struct {
	name           string
	image, strict  bool
	firstAllowance *bool
	secondTrial    bool
	rejection      string
	want           []mixedAttempt
	status         int
}

func TestMixedPoolBilling(t *testing.T) {
	yes, no := true, false
	for _, tc := range []mixedPoolCase{
		{name: "video marked trial falls back to subscription", rejection: "denied", status: 200, want: []mixedAttempt{{"trial", true}, {"paid", false}}},
		{name: "video skips confirmed unavailable trial", firstAllowance: &no, status: 200, want: []mixedAttempt{{"paid", false}}},
		{name: "image tries another entitled trial before subscription", image: true, firstAllowance: &yes, secondTrial: true, rejection: "denied", status: 200, want: []mixedAttempt{{"trial", true}, {"second", true}}},
		{name: "image paid fallback after unavailable unlimited", image: true, rejection: "denied", status: 200, want: []mixedAttempt{{"trial", true}, {"paid", false}}},
		{name: "video transport timeout", firstAllowance: &yes, rejection: "timeout", status: 200, want: []mixedAttempt{{"trial", true}}},
		{name: "image uncertain receipt", image: true, firstAllowance: &yes, rejection: "invalid receipt", status: 502, want: []mixedAttempt{{"trial", true}}},
		{name: "strict image stops after free rejection", image: true, strict: true, firstAllowance: &yes, rejection: "denied", status: 403, want: []mixedAttempt{{"trial", true}}},
	} {
		t.Run(tc.name, func(t *testing.T) { testMixedPoolBilling(t, tc) })
	}
}

func testMixedPoolBilling(t *testing.T, tc mixedPoolCase) {
	t.Helper()
	s := newVideoSystem(t)
	s.g.cfg.Global = 1
	s.server.Client().Timeout = 8 * time.Second
	credits := 30.0
	available := true
	cache := map[string]readinessCache{
		"paid":  {info: accountInfo{Status: "ready", Plan: "Ultra", WorkspaceID: "ws-paid", Credits: &credits}},
		"trial": {info: accountInfo{Status: "ready", Plan: "Ultra", WorkspaceID: "ws-trial", Credits: &credits, MCPUnlimAvailable: tc.firstAllowance, MCPTrial: tc.firstAllowance != nil && *tc.firstAllowance}},
	}
	ids := []string{"paid", "trial"}
	if tc.secondTrial {
		cache["second"] = readinessCache{info: accountInfo{Status: "ready", Plan: "Free", WorkspaceID: "ws-second", MCPTrial: true, MCPUnlimAvailable: &available}}
		ids = append(ids, "second")
	}
	info := cache["trial"].info
	trial, err := s.g.store.saveTrialNote(context.Background(), "trial", info, trialNoteChange{WorkspaceID: info.WorkspaceID, Plan: info.Plan, Active: &available})
	if err != nil {
		t.Fatal(err)
	}
	info.subscriptionTrial = trial
	cache["trial"] = readinessCache{info: info}
	s.g.registry = &accountRegistry{cache: cache}
	s.g.projects[sha256.Sum256([]byte("mixed-key"))] = project{ID: "pool", Accounts: ids}
	ctx := context.Background()
	s.g.events, err = adminrepo.Open(ctx, s.g.store.db)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var attempts []mixedAttempt
	var localJob string
	worker := &http.Client{Transport: mediaTransport(func(r *http.Request) (*http.Response, error) {
		account := r.Header.Get("X-Worker-ID")
		if r.Method == http.MethodGet && r.URL.Path == "/internal/jobs/accepted-"+account {
			cost := "0"
			if account == "paid" {
				cost = "4"
			}
			return imageTestResponse(`{"status":"completed","progress":100,"result_url":"https://media.example/result.png","credits_used":` + cost + `}`), nil
		}
		if !submitsGeneration(r.Method, r.URL.Path) {
			return nil, errors.New("unexpected worker operation")
		}
		var p struct {
			Trial     bool   `json:"trial_only"`
			Unlimited bool   `json:"unlimited_only"`
			Workspace string `json:"expected_workspace"`
		}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			return nil, err
		}
		mu.Lock()
		defer mu.Unlock()
		attempts = append(attempts, mixedAttempt{account, p.Trial || p.Unlimited})
		if p.Workspace != "ws-"+account || (tc.strict && !p.Unlimited) {
			t.Errorf("incorrect workspace or billing intent on %s: %+v", account, p)
		}
		var id, assigned string
		if err := s.g.store.db.QueryRowContext(ctx, "SELECT id,account_id FROM jobs WHERE owner_id='pool' AND idem_key='test'").Scan(&id, &assigned); err != nil {
			return nil, err
		}
		if assigned != account || (localJob != "" && localJob != id) {
			t.Errorf("reservation at dispatch: got (%s, %s), expected (%s, %s)", id, assigned, localJob, account)
		}
		localJob = id
		// A different account cannot acquire the single global slot while the
		// original task is using either its trial or its fallback reservation.
		_, _, reserveErr := s.g.store.Reserve(ctx, Job{ID: "competitor", OwnerID: "other"}, "", "digest", []string{"other"}, 1, 1)
		if !errors.Is(reserveErr, ErrCapacity) {
			t.Errorf("another job could use the active slot: %v", reserveErr)
		}
		if account == "trial" {
			switch tc.rejection {
			case "denied":
				resp := imageTestResponse(`{"Status":403,"Message":"Unlimited unavailable","unlimited_rejected":true}`)
				resp.StatusCode = 403
				return resp, nil
			case "timeout":
				return nil, context.DeadlineExceeded
			case "invalid receipt":
				return imageTestResponse(`{"id":"not a valid receipt"}`), nil
			}
		}
		return imageTestResponse(`{"id":"accepted-` + account + `"}`), nil
	})}
	s.g.workers = map[string]remote{}
	for _, id := range ids {
		s.g.workers[id] = remote{account: id, address: "http://worker.test", client: worker}
	}
	path, body := "/v1/videos", strictVideoBody
	if tc.image {
		path, body = "/v1/images/generations", strictImageBody
		// Poll the simulated receipts without account discovery replacing the
		// preconfigured trial/paid workspace states during this test.
		poller := s.g
		poller.registry = nil
		pollCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); poller.poll(pollCtx) }()
		t.Cleanup(func() { cancel(); <-done })
	}
	headers := strictBillingHeaders("test")
	if !tc.strict {
		headers.Del("X-Higgsfield-Billing-Mode")
	}
	var firstID string
	for i := range 2 {
		reply := s.request("POST", path, "mixed-key", headers, strings.NewReader(body), tc.status)
		id := reply.header.Get("X-Request-ID")
		if !tc.image {
			id = strings.TrimPrefix(reply.header.Get("Location"), "/v1/videos/")
		}
		if i == 0 {
			firstID = id
		}
		if id == "" || id != firstID {
			t.Fatalf("response lost its original task ID: first=%q now=%q", firstID, id)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(attempts, tc.want) || localJob != firstID {
		t.Fatalf("wrong dispatches for original and replay: got %v, want %v", attempts, tc.want)
	}
	j, err := s.g.store.Get(ctx, "pool", localJob)
	if err != nil {
		t.Fatal(err)
	}
	last := tc.want[len(tc.want)-1]
	if j.AccountID != last.account {
		t.Fatalf("task ended on %s, wanted %s", j.AccountID, last.account)
	}
	if tc.rejection == "timeout" || tc.rejection == "invalid receipt" {
		if j.Status != "failed" || j.CreditsUsed != nil || !strings.Contains(j.Error, submissionUnknown) {
			t.Fatalf("uncertain submission lost its billing state: %+v", j)
		}
	} else if tc.strict {
		if j.Status != "failed" || j.CreditsUsed == nil || *j.CreditsUsed != 0 || j.UpstreamID != "" {
			t.Fatalf("strict free refusal has incorrect receipt or billing: %+v", j)
		}
	} else if j.UpstreamID != "accepted-"+last.account {
		t.Fatalf("wrong final receipt: %+v", j)
	}
	if tc.image && last.account == "paid" && (j.CreditsUsed == nil || *j.CreditsUsed != 4) {
		t.Fatalf("missing final paid attempt's reported usage: %+v", j)
	}
	events, err := s.g.events.Events(ctx, adminrepo.Filters{Page: 1, Limit: 10, Search: "job.trial_fallback"})
	if err != nil {
		t.Fatal(err)
	}
	if len(events.Items) != len(tc.want)-1 {
		t.Fatalf("incorrect count of fallback events: %+v", events)
	}
	for _, event := range events.Items {
		if event.JobID != localJob || event.AccountID != "trial" || event.CreditsUsed == nil || *event.CreditsUsed != 0 {
			t.Fatalf("fallback event refers to wrong job, account, or cost: %+v", event)
		}
	}
	var count int
	if err := s.g.store.db.QueryRowContext(ctx, "SELECT count(*) FROM jobs").Scan(&count); err != nil || count != 1 {
		t.Fatalf("original and replay should share one job, count=%d, err=%v", count, err)
	}
}
