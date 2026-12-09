package service

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

func TestMCPGenerationPayment(t *testing.T) {
	engine, fixture := mcpFixture(t, "plus", "object")
	for _, tc := range []struct {
		name, fields string
		want         float64 // -1 means no verified payment.
	}{
		{"explicit debit", `"id":"job-123","payment":{"credits":0.5,"source":"credits"}`, 0.5},
		{"explicit zero", `"id":"job-123","payment":{"credits":0}`, 0},
		{"missing credits", `"id":"job-123","payment":{"source":"unlimited"}`, -1},
		{"unrelated amounts", `"id":"job-123","credits":7.5,"cost":0,"params":{"payment":{"credits":10}}`, -1},
		{"missing upstream ID", `"payment":{"credits":1}`, -1},
		{"negative", `"id":"job-123","payment":{"credits":-1}`, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture.answers["job_status"] = []string{`{"generation":{"status":"completed","result_url":"https://media.higgsfield.ai/output.png",` + tc.fields + `}}`}
			job, err := engine.Get(context.Background(), Account{}, "job-123")
			if err != nil || (tc.want < 0 && job.CreditsUsed != nil) || (tc.want >= 0 && (job.CreditsUsed == nil || *job.CreditsUsed != tc.want)) {
				t.Fatal(job, err)
			}
		})
	}
}

func TestJobPaymentPersistenceAndHistoricalLookup(t *testing.T) {
	ctx := context.Background()
	store, err := openStore(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, id := range []string{"known", "historical", "denied", "uncertain"} {
		if _, _, err := store.Reserve(ctx, Job{OwnerID: "pool", ID: id}, "", "", []string{"a"}, 10, 10); err != nil {
			t.Fatal(err)
		}
		switch id {
		case "denied", "uncertain":
			err = store.failWithStatus(ctx, "pool", id, "could not submit", 403, id == "denied")
		default:
			err = store.Submitted(ctx, "pool", id, "up-"+id)
			if err == nil {
				state := JobState{Status: "completed", ResultURL: "original"}
				if id == "known" {
					state.CreditsUsed = new(float64)
				}
				err = store.Update(ctx, "pool", id, state)
			}
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	// A repeated terminal read without a payment cannot erase a confirmed zero.
	if err := store.Update(ctx, "pool", "known", JobState{Status: "completed"}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	worker := remote{address: "http://worker.test", account: "a", client: &http.Client{Transport: mediaTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != "GET" || r.URL.Path != "/internal/jobs/up-historical" {
			t.Fatalf("unexpected worker request %s %s", r.Method, r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"status":"completed","credits_used":7.5,"result_url":"different"}`))}, nil
	})}}
	g := gateway{store: store, workers: map[string]remote{"a": worker}}
	if err := g.backfillOnePayment(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.backfillOnePayment(ctx); !errors.Is(err, sql.ErrNoRows) || calls != 1 {
		t.Fatal("repeated payment lookup", err, calls)
	}
	for id, want := range map[string]float64{"known": 0, "denied": 0, "uncertain": -1, "historical": 7.5} {
		job, err := store.Get(ctx, "pool", id)
		if err != nil || (want < 0 && job.CreditsUsed != nil) || (want >= 0 && (job.CreditsUsed == nil || *job.CreditsUsed != want)) {
			t.Fatal("unexpected stored payment", job, err)
		}
		if id == "historical" && job.ResultURL != "original" {
			t.Fatal("backfill replaced historical output")
		}
	}
}
