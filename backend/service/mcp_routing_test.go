package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestMCPGatewayPinsTrialIntentOnUncertainSubmission(t *testing.T) {
	db, err := openStore(filepath.Join(t.TempDir(), "dispatch.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cache := map[string]readinessCache{
		"paid":  {info: accountInfo{Status: "ready", Plan: "Plus", WorkspaceID: "paid-ws"}},
		"trial": {info: accountInfo{Status: "ready", MCPTrial: true, WorkspaceID: "trial-ws"}},
	}
	g := gateway{store: db, registry: &accountRegistry{cache: cache}, workers: map[string]remote{}}
	p := project{ID: "pool", Accounts: []string{"paid", "trial"}}
	calls := 0
	for _, id := range p.Accounts {
		g.workers[id] = remote{account: id, address: "http://worker.test", client: &http.Client{Transport: mediaTransport(func(req *http.Request) (*http.Response, error) {
			calls++
			var sent workerInput
			if err := json.NewDecoder(req.Body).Decode(&sent); err != nil || !sent.TrialOnly || sent.ExpectedWorkspace != "trial-ws" || sent.Model != "seedance_2_0" || req.Header.Get("X-Worker-ID") != "trial" {
				t.Fatalf("invalid internal billing intent: %+v %v", sent, err)
			}
			return nil, io.ErrUnexpectedEOF
		})}}
	}
	create := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/v1/videos", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "same")
		w := httptest.NewRecorder()
		g.create(w, req, p)
		return w
	}
	bad := create(`{"model":"seedance_2_0","prompt":"test","trial_only":false}`)
	if bad.Code != 400 || calls != 0 {
		t.Fatalf("accepted client-injected billing intent: %d", bad.Code)
	}
	injected := create(`{"model":"seedance_2_0","prompt":"test","expected_workspace":"paid-ws"}`)
	if injected.Code != 400 || calls != 0 {
		t.Fatalf("accepted client-injected workspace: %d", injected.Code)
	}
	body := `{"model":"seedance_2_0","prompt":"test"}`
	first := create(body)
	delete(cache, "trial")
	replay := create(body)
	if calls != 1 || first.Code != 200 || replay.Code != 200 || first.Header().Get("Location") != replay.Header().Get("Location") || !strings.Contains(replay.Body.String(), submissionUnknown) {
		t.Fatalf("replayed uncertain request: calls=%d first=%s replay=%s", calls, first.Body.String(), replay.Body.String())
	}
}

func TestMCPTrialCandidatesDependOnBillingAndRequest(t *testing.T) {
	zero := 0.0
	g := gateway{registry: &accountRegistry{cache: map[string]readinessCache{
		"active": {info: accountInfo{Status: "ready", MCPTrial: true, Credits: &zero}},
		"plus":   {info: accountInfo{Status: "ready", Plan: "Plus"}},
		"free":   {info: accountInfo{Status: "ready", Plan: "Free"}},
		"empty":  {info: accountInfo{Status: "ready", Plan: "Ultra", Credits: &zero}},
		"future": {info: accountInfo{Status: "ready", Plan: "unrecognized"}},
		"login":  {info: accountInfo{Status: "login_required", MCPTrial: true}},
	}}}
	p := project{ID: "pool", Accounts: []string{"free", "plus", "empty", "active", "future", "login"}}
	for _, c := range []struct {
		model, size, seconds string
		reference            []byte
		eligible             bool
	}{
		{"seedance_2_0", "720x1280", "15", nil, true},
		{"seedance_2_5", "854x480", "30", nil, true},
		{"seedance_2_5", "1280x720", "15", nil, true},
		{"seedance_2_0", "1920x1080", "4", nil, false},
		{"seedance_2_5", "854x480", "4", []byte("reference"), false},
		{"kling3_0_turbo", "1280x720", "5", nil, false},
		{"seedance1_5", "1280x720", "4", nil, false},
	} {
		tiers := g.generationAccounts(p, input{Model: c.model, Size: c.size, Seconds: c.seconds, Reference: c.reference})
		if !slices.Equal(tiers.regular, []string{"plus"}) || (c.eligible && !slices.Equal(tiers.trial, []string{"active"})) || (!c.eligible && len(tiers.trial) != 0) {
			t.Fatalf("candidates for %+v: %+v", c, tiers)
		}
	}
}

func TestMCPTrialRotationAndIdempotencyAcrossEntitlementChanges(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "routing.sqlite")
	open := func() *Store {
		t.Helper()
		db, err := openStore(path)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	s := open()
	defer func() { s.Close() }()
	tiers := accountTiers{ready: true, trial: []string{"t1", "t2"}, regular: []string{"p1", "p2"}}
	reserve := func(id string, options accountTiers) (Job, bool, error) {
		return s.reserveTiered(ctx, Job{ID: id, OwnerID: "pool"}, id, "digest", options, 1, 8)
	}
	want := func(id, account string, options accountTiers) {
		t.Helper()
		j, fresh, err := reserve(id, options)
		if err != nil || !fresh || j.AccountID != account {
			t.Fatalf("%s: account=%s fresh=%t err=%v", id, j.AccountID, fresh, err)
		}
	}
	want("1", "t1", tiers)
	want("2", "t2", tiers)
	want("3", "p1", tiers)
	// Both rotation cursors must survive restarts and changes in the other tier.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	if err := s.Fail(ctx, "pool", "1", "test finished"); err != nil {
		t.Fatal(err)
	}
	want("4", "t1", tiers)
	want("5", "p2", tiers)
	none := accountTiers{ready: true, trial: []string{"expired"}, trialExpiry: map[string]int64{"expired": time.Now().Unix() - 1}}
	if _, _, err := reserve("6", none); !errors.Is(err, errNoEligibleAccounts) {
		t.Fatalf("expired trial selected: %v", err)
	}
	if j, fresh, err := reserve("1", none); err != nil || fresh || j.ID != "1" || j.AccountID != "t1" {
		t.Fatalf("replay after expiry: %+v %t %v", j, fresh, err)
	}
}

func TestMCPConcurrentReservationsPreferTrialCapacity(t *testing.T) {
	s, err := openStore(filepath.Join(t.TempDir(), "parallel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	tiers := accountTiers{trial: []string{"t1", "t2"}, regular: []string{"p1", "p2"}}
	type outcome struct {
		account string
		err     error
	}
	results := make(chan outcome, 8)
	for i := range 8 {
		go func() {
			id := fmt.Sprint(i)
			j, _, err := s.reserveTiered(context.Background(), Job{ID: id, OwnerID: "pool"}, id, "", tiers, 3, 8)
			results <- outcome{j.AccountID, err}
		}()
	}
	counts := map[string]int{}
	for range 8 {
		result := <-results
		if result.err != nil {
			t.Error(result.err)
		}
		counts[result.account]++
	}
	if counts["t1"] != 3 || counts["t2"] != 3 || counts["p1"] != 1 || counts["p2"] != 1 {
		t.Fatalf("concurrent allocation: %v", counts)
	}
}
