package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
)

func TestMCPUnauthorizedRetryBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, denied  string
		write, always bool
		wantCalls     int64
		wantError     bool
	}{
		{"handshake before submission", "initialize", true, false, 1, false},
		{"initialized before submission", "notifications/initialized", true, false, 1, false},
		{"read rejected", "tools/call", false, false, 2, false},
		{"submission rejected", "tools/call", true, false, 1, true},
		{"fresh authorization also rejected", "tools/call", false, true, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls, denials atomic.Int64
			rpc := testRPC(t, func(w http.ResponseWriter, r *http.Request) {
				var req mcpRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				if req.Method == "tools/call" {
					calls.Add(1)
				}
				if req.Method == tc.denied && (bearer(r) == "stale" || tc.always) {
					denials.Add(1)
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				switch req.Method {
				case "initialize":
					if r.Header.Get("Mcp-Session-Id") != "" {
						t.Error("new authorization reused a prior session")
					}
					testMCPInitialize(w, req.ID, bearer(r)+"-session")
				case "notifications/initialized":
					if r.Header.Get("Mcp-Session-Id") != bearer(r)+"-session" {
						t.Error("notification used another authorization's session")
					}
					w.WriteHeader(http.StatusAccepted)
				case "tools/call":
					if r.Header.Get("Mcp-Session-Id") != bearer(r)+"-session" {
						t.Error("request used another authorization's session")
					}
					testMCPEnvelope(w, req.ID, map[string]any{"content": []any{}})
				default:
					t.Errorf("unexpected method %s", req.Method)
					w.WriteHeader(http.StatusBadRequest)
				}
			})
			current := "stale"
			invalidations := 0
			rpc.token = func(context.Context) (string, error) { return current, nil }
			rpc.invalidate = func(s string) {
				if s != current {
					t.Error("incorrect access token invalidated")
				}
				invalidations++
				current = "fresh"
			}
			ctx := context.Background()
			_, err := rpc.call(ctx, "operation", nil, tc.write)
			var rejection *UpstreamError
			if tc.wantError != (err != nil) || err != nil && (!errors.As(err, &rejection) || rejection.Status != http.StatusUnauthorized) {
				t.Fatalf("unexpected error: %v", err)
			}
			if calls.Load() != tc.wantCalls || invalidations == 0 || int64(invalidations) != denials.Load() {
				t.Fatalf("calls=%d denials=%d invalidations=%d", calls.Load(), denials.Load(), invalidations)
			}
			if tc.write && tc.wantError {
				if _, err = rpc.call(ctx, "read", nil, false); err != nil || calls.Load() != 2 {
					t.Fatal("subsequent request did not use the renewed authorization", err)
				}
			}
		})
	}
}
