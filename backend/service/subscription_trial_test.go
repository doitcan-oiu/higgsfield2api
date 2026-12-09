package service

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestReportedSubscriptionTrial(t *testing.T) {
	for _, tc := range []struct {
		raw, source string
		active      bool
		expiry      int64
	}{
		{`{"subscription_plan_type":"ultra","free_gens":[],"credits":10}`, "", false, 0},
		{`{"trial":null,"limits":[],"free_trial":{"status":"offered"}} `, "", false, 0},
		{`{"mcp_trial":{"active":true}}`, "", false, 0},
		{`{"subscription":{"is_trial":"true"}}`, "", false, 0},
		{`{"subscription":{"status":"trialing","trial_end":"2099-01-01T00:00:00Z"}}`, "upstream", true, 4070908800},
		{`{"subscription_status":"trialing","subscription_trial_expires_at":9466848000000}`, "upstream", true, 9466848000},
		{`{"subscription_status":"trialing","subscription_trial_expires_at":946684800}`, "upstream", false, 946684800},
		{`{"subscription":{"status":"active"}}`, "upstream", false, 0},
		{`{"is_subscription_trial":true}`, "upstream", true, 0},
	} {
		var o toolObject
		if err := json.Unmarshal([]byte(tc.raw), &o); err != nil {
			t.Fatal(err)
		}
		got := reportedSubscriptionTrial(o)
		if got.Source != tc.source || got.Active != tc.active || got.ExpiresAt != tc.expiry {
			t.Errorf("%s = %+v", tc.raw, got)
		}
	}
}

func TestSubscriptionTrialBindingAndAuthority(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "jobs.sqlite")
	s, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	info := accountInfo{Status: "ready", WorkspaceID: "ws1", Plan: "Ultra"}
	active := true
	change := trialNoteChange{Active: &active, WorkspaceID: "ws1", Plan: "ultra"}
	if _, err := s.saveTrialNote(ctx, "a", info, change); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	notes, err := s.trialNotes(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := notes.display("a", info); !got.Active || got.Source != "manual" || got.ExpiresAt != 0 {
		t.Fatal(got)
	}
	if got := notes.display("b", info); got.Source != "" {
		t.Fatal("note leaked across accounts")
	}
	changed := info
	changed.WorkspaceID = "ws2"
	if got := notes.display("a", changed); got.Source != "" {
		t.Fatal("note leaked across workspaces")
	}
	if _, err := s.saveTrialNote(ctx, "a", changed, change); err == nil {
		t.Fatal("accepted stale workspace")
	}
	changed = info
	changed.Plan = "Plus"
	if got := notes.display("a", changed); got.Source != "" {
		t.Fatal("note leaked across plans")
	}
	changed = info
	changed.subscriptionTrial = subscriptionTrial{Source: "upstream"}
	if got := notes.display("a", changed); got.Active || got.Source != "upstream" {
		t.Fatal("explicit upstream status lost")
	}
	if _, err := s.saveTrialNote(ctx, "a", changed, change); err == nil {
		t.Fatal("overwrote upstream status")
	}
	if _, err := s.db.Exec("UPDATE subscription_trial_notes SET expires_at=?", time.Now().Unix()-1); err != nil {
		t.Fatal(err)
	}
	notes, err = s.trialNotes(ctx, "a")
	if err != nil || notes.display("a", info).Active {
		t.Fatal("expired note still active", err)
	}
	active = false
	if _, err := s.saveTrialNote(ctx, "a", info, change); err != nil {
		t.Fatal(err)
	}
	notes, err = s.trialNotes(ctx, "a")
	if err != nil || len(notes) != 0 {
		t.Fatal("did not remove note", err)
	}
	if _, err := s.db.Exec("INSERT INTO managed_accounts(id,created_at,state) VALUES('a',0,'deleted')"); err != nil {
		t.Fatal(err)
	}
	active = true
	_, err = s.saveTrialNote(ctx, "a", info, change)
	var up *UpstreamError
	if !errors.As(err, &up) || up.Status != 409 {
		t.Fatal("accepted edit after account removal", err)
	}
}
