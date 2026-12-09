package service

import (
	"context"
	"path/filepath"
	"testing"
)

func TestPromptTokensPersistAcrossPollingRestartAndReplay(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "jobs.db")
	store, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	count := int64(37)
	job, fresh, err := store.Reserve(ctx, Job{ID: "video", OwnerID: "studio", Model: "seedance_2_5", PromptTokens: &count}, "idem", "digest", []string{"first"}, 10, 10)
	if err != nil || !fresh || job.PromptTokens == nil || *job.PromptTokens != count {
		t.Fatalf("reserved=%+v fresh=%v error=%v", job, fresh, err)
	}
	job, err = store.reassignUnsubmitted(ctx, job, accountTiers{regular: []string{"second"}}, 10, 10)
	if err != nil || job.AccountID != "second" || job.PromptTokens == nil || *job.PromptTokens != count {
		t.Fatalf("reassigned=%+v error=%v", job, err)
	}
	if err := store.Submitted(ctx, "studio", "video", "upstream-video"); err != nil {
		t.Fatal(err)
	}
	pending, _, err := store.dueJob(ctx, "second", nil)
	if err != nil || pending.ID != "video" || pending.PromptTokens == nil || *pending.PromptTokens != count {
		t.Fatalf("polling lost prompt count: %+v error=%v", pending, err)
	}
	charge := 7.5
	if err := store.Update(ctx, "studio", "video", JobState{Status: "completed", CreditsUsed: &charge}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	job, err = store.Get(ctx, "studio", "video")
	if err != nil || job.Status != "completed" || job.PromptTokens == nil || *job.PromptTokens != count || job.CreditsUsed == nil || *job.CreditsUsed != charge {
		t.Fatalf("restored=%+v error=%v", job, err)
	}
	differentCount := int64(99)
	replay, fresh, err := store.Reserve(ctx, Job{ID: "ignored", OwnerID: "studio", Model: "seedance_2_5", PromptTokens: &differentCount}, "idem", "digest", nil, 10, 10)
	if err != nil || fresh || replay.ID != "video" || replay.PromptTokens == nil || *replay.PromptTokens != count {
		t.Fatalf("replay replaced original count: %+v fresh=%v error=%v", replay, fresh, err)
	}
}

func TestPromptTokensMigrationAndImageIsolation(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy.db")
	store, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	mixed := int64(698) // One text token plus 697 image tokens from the old estimator.
	if _, _, err := store.Reserve(ctx, Job{ID: "legacy", OwnerID: "studio", Model: "seedance_2_0", PromptTokens: &mixed}, "legacy", "digest", []string{"a"}, 10, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec("ALTER TABLE jobs RENAME COLUMN text_prompt_tokens TO prompt_tokens"); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := store.Get(ctx, "studio", "legacy")
	if err != nil || legacy.PromptTokens != nil || legacy.Model != "seedance_2_0" {
		t.Fatalf("migration changed legacy job: %+v error=%v", legacy, err)
	}
	var preserved int64
	if err := store.db.QueryRow("SELECT prompt_tokens FROM jobs WHERE id='legacy'").Scan(&preserved); err != nil || preserved != mixed {
		t.Fatalf("legacy mixed count after migration: %d, %v", preserved, err)
	}
	count := int64(25)
	replay, fresh, err := store.Reserve(ctx, Job{ID: "ignored", OwnerID: "studio", PromptTokens: &count}, "legacy", "digest", nil, 10, 10)
	if err != nil || fresh || replay.PromptTokens != nil {
		t.Fatalf("replay invented legacy count: %+v fresh=%v error=%v", replay, fresh, err)
	}
	zero := int64(0)
	for _, tc := range []struct {
		id, kind string
		input    *int64
		want     *int64
	}{
		{"video", "video", &count, &count},
		{"empty-prompt", "video", &zero, &zero},
		{"image", "image", &count, nil},
		{"unknown", "video", nil, nil},
	} {
		job, _, err := store.Reserve(ctx, Job{ID: tc.id, OwnerID: "studio", Kind: tc.kind, PromptTokens: tc.input}, tc.id, "digest", []string{"a"}, 10, 10)
		if err != nil || (tc.want == nil && job.PromptTokens != nil) || (tc.want != nil && (job.PromptTokens == nil || *job.PromptTokens != *tc.want)) {
			t.Fatalf("%s returned %+v error=%v", tc.id, job, err)
		}
		job, err = store.Get(ctx, "studio", tc.id)
		if err != nil || (tc.want == nil && job.PromptTokens != nil) || (tc.want != nil && (job.PromptTokens == nil || *job.PromptTokens != *tc.want)) {
			t.Fatalf("%s persisted %+v error=%v", tc.id, job, err)
		}
	}
}
