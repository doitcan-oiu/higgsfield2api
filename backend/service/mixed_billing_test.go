package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMixedPoolTrialAndPaidCandidates(t *testing.T) {
	for _, tc := range []struct {
		name        string
		info        accountInfo
		trial, paid bool
	}{
		{"manual trial without allowance report", accountInfo{subscriptionTrial: subscriptionTrial{Active: true, Source: "manual"}}, true, false},
		{"manual trial rejected by upstream", accountInfo{subscriptionTrial: subscriptionTrial{Active: true, Source: "manual"}, MCPUnlimAvailable: new(bool)}, false, false},
		{"ended trial without paid confirmation", accountInfo{subscriptionTrial: subscriptionTrial{Source: "manual", ExpiresAt: 1}}, false, false},
		{"trial with other free models", accountInfo{subscriptionTrial: subscriptionTrial{Active: true, Source: "upstream"}, MCPUnlimModels: []string{"gpt_image_2"}}, false, false},
		{"regular", accountInfo{}, false, true},
		{"active subscriber with the free model", accountInfo{subscriptionTrial: subscriptionTrial{Source: "upstream", Lifecycle: "active"}, MCPTrial: true, MCPUnlimModels: []string{"seedance_2_5"}}, true, false},
		{"active subscriber with a different free model", accountInfo{subscriptionTrial: subscriptionTrial{Source: "upstream", Lifecycle: "active"}, MCPTrial: true, MCPUnlimModels: []string{"seedance_2_0"}}, false, true},
		{"legacy trial missing model", accountInfo{MCPTrial: true, MCPUnlimModels: []string{}}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := tc.info
			info.WorkspaceID, info.Plan, info.Status = "ws", "ultra", "ready"
			g := gateway{registry: &accountRegistry{cache: map[string]readinessCache{"a": {info: info}}}}
			tiers := g.generationAccounts(project{ID: "pool", Accounts: []string{"a"}}, input{Model: "seedance_2_5", Seconds: "5", Size: "1280x720"})
			if slices.Contains(tiers.trial, "a") != tc.trial || slices.Contains(tiers.regular, "a") != tc.paid {
				t.Fatal(tiers)
			}
			if tc.trial && info.subscriptionTrial.Active && tiers.trialPlan["a"] != "ultra" {
				t.Fatal("missing subscription binding")
			}
			_, guarded := tiers.paidNoteBindings["a"]
			if guarded != (tc.paid && info.Source != "upstream") {
				t.Fatal("incorrect manual note guard", tiers)
			}
		})
	}
}

func TestMixedPoolTrialPlanRecheckedAtWorker(t *testing.T) {
	for _, tc := range []struct {
		name, balance string
		refused       bool
	}{
		{"manually labeled working plan", `{"plan":"ultra"}`, false},
		{"upstream trial", `{"plan":"ultra","subscription_status":"trialing"}`, false},
		{"formerly trial, now regular", `{"plan":"ultra","subscription_status":"active"}`, true},
		{"different plan", `{"plan":"plus"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, fixture := mcpFixture(t, "ultra", "object")
			fixture.answers["balance"] = []string{tc.balance}
			if !tc.refused {
				fixture.answers["generate_video"] = []string{`{"job_id":"free-job"}`}
			}
			fixture.onCall = func(name string, args map[string]any) {
				if name == "generate_video" && args["params"].(map[string]any)["use_unlim"] != true {
					t.Fatal("trial submitted on credits")
				}
			}
			req := GenerateRequest{Model: "seedance_2_5", Size: "1280x720", Seconds: "4", Prompt: "lake", TrialOnly: true, ExpectedWorkspace: "workspace-1", TrialPlan: "ultra"}
			id, err := e.Create(context.Background(), Account{}, req)
			if tc.refused {
				var up *UpstreamError
				if id != "" || !errors.As(err, &up) || !up.UnlimitedRejected || !up.BeforeGeneration || up.Uncertain {
					t.Fatal(id, err)
				}
			} else if err != nil || id != "free-job" {
				t.Fatal(id, err)
			}
		})
	}
}

func TestManualTrialCacheTracksEditsAndProbes(t *testing.T) {
	ctx := context.Background()
	s, err := openStore(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.db.Exec("INSERT INTO account_readiness(id) VALUES('a')"); err != nil {
		t.Fatal(err)
	}
	response := `{"status":"ready","workspace_id":"ws","plan":"Ultra"}`
	worker := remote{account: "a", address: "http://worker.test", client: &http.Client{Transport: mediaTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(response))}, nil
	})}}
	g := gateway{store: s, registry: &accountRegistry{cache: map[string]readinessCache{}, probes: map[string]*sync.Mutex{}}, workers: map[string]remote{"a": worker}}
	info, err := g.refreshReadiness(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	active := true
	change := trialNoteChange{WorkspaceID: "ws", Plan: "ultra", Active: &active}
	for _, enabled := range []bool{true, false, true} {
		active = enabled
		if _, err := g.updateTrialNote(ctx, "a", info, change); err != nil {
			t.Fatal(err)
		}
		if g.cachedReadiness("a").Active != enabled {
			t.Fatal("edit not applied to current pool")
		}
		info, err = g.refreshReadiness(ctx, "a")
		if err != nil || info.Active != enabled || g.cachedReadiness("a").Active != enabled {
			t.Fatal("probe lost manual trial state", info, err)
		}
	}
	response = `{"status":"ready","workspace_id":"second","plan":"Ultra"}`
	info, err = g.refreshReadiness(ctx, "a")
	if err != nil || info.Active || info.Source != "" || g.registry.cache["a"].next.Before(time.Now()) {
		t.Fatal("note followed a different workspace", info, err)
	}
}

func TestPinnedAndSharedTrialAliases(t *testing.T) {
	r := &accountRegistry{cache: map[string]readinessCache{}, managed: map[string]remote{"dynamic": {}}}
	paid := readinessCache{billingKey: "same", info: accountInfo{Status: "ready", Plan: "Ultra", WorkspaceID: "ws"}}
	marked := paid
	marked.info.subscriptionTrial = subscriptionTrial{Source: "manual", Active: true}
	r.setReadiness("paid-alias", paid)
	r.setReadiness("dynamic", marked)
	g := gateway{registry: r}
	in := input{Model: "seedance_2_5", Size: "1280x720", Seconds: "5"}
	pinned := project{ID: "pinned", Accounts: []string{"paid-alias", "legacy"}}
	pool := project{ID: "pool", Accounts: []string{"paid-alias"}}
	check := func(p project, trial, regular []string) {
		t.Helper()
		tiers := g.generationAccounts(p, in)
		if !slices.Equal(tiers.trial, trial) || !slices.Equal(tiers.regular, regular) {
			t.Fatal("unexpected candidates", p, tiers)
		}
	}
	check(pool, []string{"dynamic"}, nil)
	check(pinned, nil, []string{"legacy"})
	pinned.Accounts = []string{"dynamic"}
	check(pinned, []string{"dynamic"}, nil)
	r.markUnknown("dynamic", time.Time{})
	check(pool, nil, nil)
	check(pinned, nil, nil)
	r.removeReadiness("dynamic")
	check(pool, nil, []string{"paid-alias"})
}

func TestColdPinnedAccountWithSavedTrialNote(t *testing.T) {
	ctx := context.Background()
	s, err := openStore(filepath.Join(t.TempDir(), "pool.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.db.Exec("INSERT INTO subscription_trial_notes VALUES('a','ws','ultra',0)"); err != nil {
		t.Fatal(err)
	}
	g := gateway{store: s, workers: map[string]remote{"a": {}, "b": {}}}
	if err = g.initRegistry(ctx, "", ""); err != nil {
		t.Fatal(err)
	}
	tiers := g.generationAccounts(project{ID: "pinned", Accounts: []string{"a", "b"}}, input{Model: "seedance_2_5", Size: "1280x720", Seconds: "4"})
	if !slices.Equal(tiers.regular, []string{"b"}) || len(tiers.trial) != 0 {
		t.Fatal("unverified saved trial offered for paid dispatch", tiers)
	}
}
