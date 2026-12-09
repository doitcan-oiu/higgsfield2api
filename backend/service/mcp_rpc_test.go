package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testRPC(t *testing.T, handler http.HandlerFunc) *mcpRPC {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	rpc := newMCPRPC(func(context.Context) (string, error) { return "fake-test-token", nil })
	rpc.endpoint = srv.URL
	return rpc
}

func testMCPEnvelope(w http.ResponseWriter, id uint64, result any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func testMCPInitialize(w http.ResponseWriter, id uint64, session string) {
	if session != "" {
		w.Header().Set("Mcp-Session-Id", session)
	}
	testMCPEnvelope(w, id, map[string]any{
		"protocolVersion": "2025-03-26",
		"capabilities":    map[string]any{"tools": map[string]any{}},
		"serverInfo":      map[string]string{"name": "test", "version": "1"},
	})
}

func TestMCPElectronStreamAndCatalog(t *testing.T) {
	var init, initialized, lists, calls atomic.Int64
	rpc := testRPC(t, func(w http.ResponseWriter, r *http.Request) {
		if bearer(r) != "fake-test-token" || r.Header.Get("Accept") != "application/json, text/event-stream" || r.Header.Get("Content-Type") != "application/json" {
			t.Error("missing bearer or media types")
		}
		if r.Header.Get("User-Agent") != mcpUserAgent {
			t.Error("MCP request did not send the Electron User-Agent")
		}
		if _, ok := r.Header["Accept-Encoding"]; ok {
			t.Error("MCP request advertised compression")
		}
		var req struct {
			ID     uint64
			Method string
			Params map[string]any
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			w.WriteHeader(400)
			return
		}
		wantSession := "session-A"
		if req.Method == "initialize" {
			wantSession = ""
		}
		if r.Header.Get("Mcp-Session-Id") != wantSession || r.Header.Get("MCP-Protocol-Version") != "" {
			t.Error("request headers differ from the reference client")
		}
		switch req.Method {
		case "initialize":
			init.Add(1)
			info, _ := req.Params["clientInfo"].(map[string]any)
			if req.Params["protocolVersion"] != "2024-11-05" || info["name"] != "claude" || info["version"] != "1.0" {
				t.Error("incorrect initialization")
			}
			testMCPInitialize(w, req.ID, "session-A")
		case "notifications/initialized":
			if req.ID != 0 || req.Params == nil || len(req.Params) != 0 || init.Load() != 1 {
				t.Error("incorrect initialized notification")
			}
			initialized.Add(1)
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			if initialized.Load() != 1 {
				t.Error("listed tools before the initialized notification")
			}
			lists.Add(1)
			schema := map[string]string{"type": "object"}
			if req.Params["cursor"] == "page-2" {
				testMCPEnvelope(w, req.ID, map[string]any{"tools": []any{map[string]any{"name": "lookup", "inputSchema": schema}}})
				return
			}
			testMCPEnvelope(w, req.ID, map[string]any{"tools": []any{map[string]any{"name": "submit", "inputSchema": schema}}, "nextCursor": "page-2"})
		case "tools/call":
			if initialized.Load() != 1 {
				t.Error("called tool before the initialized notification")
			}
			calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			fmt.Fprint(w, ": keepalive\r\n\r\nevent: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\n")
			fmt.Fprintf(w, "event: message\nid: event-one\ndata: {\"jsonrpc\":\"2.0\",\"id\":%d,\ndata: \"result\":{\"content\":[{\"type\":\"text\",\"text\":\"ok\"}],\"structuredContent\":{\"status\":\"ok\"}}}\n\n", req.ID)
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
				t.Error("MCP result blocked on EOF")
			}
		default:
			t.Errorf("unexpected method %s", req.Method)
			w.WriteHeader(400)
		}
	})
	ctx := context.Background()
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			catalog, err := rpc.tools(ctx)
			if err != nil || len(catalog) != 2 || catalog[1].Name != "lookup" {
				t.Errorf("catalog or pagination failed: %v", err)
				return
			}
			got, err := rpc.call(ctx, "lookup", map[string]any{"key": "a"}, false)
			if err != nil || len(got.Content) != 1 || got.Content[0].Text != "ok" || string(got.StructuredContent) != `{"status":"ok"}` {
				t.Errorf("stream failed: %v", err)
			}
		}()
	}
	wg.Wait()
	if init.Load() != 1 || initialized.Load() != 1 || lists.Load() != 2 || calls.Load() != 8 {
		t.Fatal("unexpected initialization, notification, list or call counts", init.Load(), initialized.Load(), lists.Load(), calls.Load())
	}
}

func TestMCPElectronHandshakeKeepsClientProtocol(t *testing.T) {
	for _, result := range []string{`{}`, `{"protocolVersion":"2024-11-05","capabilities":{"tools":{}}}`, `{"protocolVersion":"2025-11-25","capabilities":{}}`, `{"protocolVersion":"unknown"}`} {
		t.Run(result, func(t *testing.T) {
			var mu sync.Mutex
			var methods []string
			rpc := testRPC(t, func(w http.ResponseWriter, r *http.Request) {
				var req mcpRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				mu.Lock()
				methods = append(methods, req.Method)
				mu.Unlock()
				wantSession := "server-session"
				if req.Method == "initialize" {
					wantSession = ""
				}
				if r.Header.Get("MCP-Protocol-Version") != "" || r.Header.Get("Mcp-Session-Id") != wantSession {
					t.Error("incorrect Electron session headers")
				}
				switch req.Method {
				case "initialize":
					w.Header().Set("Mcp-Session-Id", "server-session")
					testMCPEnvelope(w, req.ID, json.RawMessage(result))
				case "notifications/initialized":
					if req.ID != 0 {
						t.Error("notification has a request ID")
					}
					w.WriteHeader(http.StatusAccepted)
				case "tools/call":
					testMCPEnvelope(w, req.ID, map[string]any{"content": []any{}})
				default:
					t.Errorf("unexpected method %s", req.Method)
					w.WriteHeader(http.StatusBadRequest)
				}
			})
			if _, err := rpc.call(context.Background(), "read", nil, false); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			if !reflect.DeepEqual(methods, []string{"initialize", "notifications/initialized", "tools/call"}) {
				t.Fatalf("unexpected RPC sequence: %v", methods)
			}
		})
	}
}

func TestMCPStatelessNotFoundDoesNotReplayRequests(t *testing.T) {
	var init, reads, writes atomic.Int64
	rpc := testRPC(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     uint64
			Method string
			Params struct{ Name string }
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "initialize":
			init.Add(1)
			testMCPInitialize(w, req.ID, "")
		case "tools/call":
			if req.Params.Name == "mutation" {
				writes.Add(1)
				w.WriteHeader(404)
				return
			}
			if reads.Add(1) == 1 {
				w.WriteHeader(404)
				return
			}
			testMCPEnvelope(w, req.ID, map[string]any{"content": []any{}})
		}
	})
	ctx := context.Background()
	if _, err := rpc.call(ctx, "read", nil, false); err == nil || reads.Load() != 1 || init.Load() != 1 {
		t.Fatal("read was replayed after HTTP 404", err)
	}
	_, err := rpc.call(ctx, "mutation", nil, true)
	var upstream *UpstreamError
	if !errors.As(err, &upstream) || !upstream.Uncertain || writes.Load() != 1 || reads.Load() != 1 || init.Load() != 1 {
		t.Fatal("incorrect retry boundary", err)
	}
	if _, err = rpc.call(ctx, "read", nil, false); err != nil || reads.Load() != 2 || init.Load() != 1 {
		t.Fatal("HTTP 404 invalidated local initialization state", err)
	}
}

func TestMCPSessionExpiredReadReinitializesOnce(t *testing.T) {
	for _, permanent := range []bool{false, true} {
		t.Run(fmt.Sprintf("permanent=%v", permanent), func(t *testing.T) {
			var initializes, notifications, calls atomic.Int64
			rpc := testRPC(t, func(w http.ResponseWriter, r *http.Request) {
				var req mcpRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				switch req.Method {
				case "initialize":
					if r.Header.Get("Mcp-Session-Id") != "" {
						t.Error("reinitialization sent an expired session")
					}
					testMCPInitialize(w, req.ID, fmt.Sprintf("session-%d", initializes.Add(1)))
				case "notifications/initialized":
					notifications.Add(1)
					w.WriteHeader(http.StatusAccepted)
				case "tools/call":
					if r.Header.Get("Mcp-Session-Id") != fmt.Sprintf("session-%d", initializes.Load()) {
						t.Error("read reused the expired session")
					}
					if calls.Add(1) == 1 || permanent {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					testMCPEnvelope(w, req.ID, map[string]any{"content": []any{}})
				}
			})
			_, err := rpc.call(context.Background(), "balance", nil, false)
			if permanent {
				var upstream *UpstreamError
				if !errors.As(err, &upstream) || upstream.Status != 502 || upstream.Uncertain {
					t.Fatal("persistent session failure lost read error semantics", err)
				}
			} else if err != nil {
				t.Fatal("read did not recover from session expiry", err)
			}
			if initializes.Load() != 2 || notifications.Load() != 2 || calls.Load() != 2 {
				t.Fatal("read recovery must perform exactly one additional handshake and attempt", initializes.Load(), notifications.Load(), calls.Load())
			}
		})
	}
}

func TestMCPSessionExpiredWriteIsNotReplayed(t *testing.T) {
	var initializes, writes, reads atomic.Int64
	rpc := testRPC(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     uint64
			Method string
			Params struct{ Name string }
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "initialize":
			testMCPInitialize(w, req.ID, fmt.Sprintf("session-%d", initializes.Add(1)))
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/call":
			if req.Params.Name == "generate_video" {
				writes.Add(1)
				w.WriteHeader(http.StatusNotFound)
				return
			}
			reads.Add(1)
			if r.Header.Get("Mcp-Session-Id") != "session-2" {
				t.Error("later request did not establish a new session")
			}
			testMCPEnvelope(w, req.ID, map[string]any{"content": []any{}})
		}
	})
	_, err := rpc.call(context.Background(), "generate_video", nil, true)
	var upstream *UpstreamError
	if !errors.As(err, &upstream) || upstream.Status != 502 || !upstream.Uncertain || writes.Load() != 1 || initializes.Load() != 1 {
		t.Fatal("session expiry replayed a mutation or changed uncertain error semantics", err, writes.Load(), initializes.Load())
	}
	if _, err := rpc.call(context.Background(), "balance", nil, false); err != nil || initializes.Load() != 2 || writes.Load() != 1 || reads.Load() != 1 {
		t.Fatal("later request could not recover without replaying the mutation", err)
	}
}

func TestMCPRejectsInvalidResponseWithoutResubmitting(t *testing.T) {
	for _, bad := range []string{"disconnected", "mismatched-id", "invalid-result", "bad-json", "server-error"} {
		t.Run(bad, func(t *testing.T) {
			var calls atomic.Int64
			rpc := testRPC(t, func(w http.ResponseWriter, r *http.Request) {
				var req mcpRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				switch req.Method {
				case "initialize":
					testMCPInitialize(w, req.ID, "test")
				case "tools/call":
					calls.Add(1)
					switch bad {
					case "disconnected":
						conn, _, _ := w.(http.Hijacker).Hijack()
						conn.Close()
					case "mismatched-id":
						testMCPEnvelope(w, req.ID+100, map[string]any{"content": []any{}})
					case "invalid-result":
						testMCPEnvelope(w, req.ID, nil)
					case "bad-json":
						w.Header().Set("Content-Type", "application/json")
						fmt.Fprint(w, "do-not-disclose")
					case "server-error":
						http.Error(w, "do-not-disclose", 500)
					}
				}
			})
			_, err := rpc.call(context.Background(), "create", nil, true)
			var e *UpstreamError
			if !errors.As(err, &e) || !e.Uncertain || calls.Load() != 1 || strings.Contains(err.Error(), "do-not-disclose") {
				t.Fatal("invalid submission outcome", err)
			}
		})
	}
}

func TestMCPDirectAndProxyHaveSeparateInitialization(t *testing.T) {
	var mu sync.Mutex
	var routes []string
	handler := func(route string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			var req mcpRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch req.Method {
			case "initialize":
				if r.Header.Get("Mcp-Session-Id") != "" {
					t.Error("initialization reused the previous route's session")
				}
				routes = append(routes, route)
				testMCPInitialize(w, req.ID, route)
			case "notifications/initialized":
				if r.Header.Get("Mcp-Session-Id") != route {
					t.Error("notification used another route's session")
				}
				w.WriteHeader(http.StatusAccepted)
			case "tools/call":
				if r.Header.Get("Mcp-Session-Id") != route {
					t.Error("request used another route's session")
				}
				testMCPEnvelope(w, req.ID, map[string]any{"content": []any{}})
			}
		}
	}
	rpc := testRPC(t, handler("direct"))
	proxy := httptest.NewServer(handler("proxy"))
	defer proxy.Close()
	ctx := context.Background()
	for _, route := range []string{"", proxy.URL, proxy.URL, ""} {
		if _, err := rpc.call(context.WithValue(ctx, upstreamProxyKey{}, route), "read", nil, false); err != nil {
			t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(routes, []string{"direct", "proxy", "direct"}) {
		t.Fatal("unexpected routing", routes)
	}
}

func TestMCPStatelessCatalogFollowsAuthorization(t *testing.T) {
	var initializes atomic.Int64
	rpc := testRPC(t, func(w http.ResponseWriter, r *http.Request) {
		var req mcpRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "initialize":
			initializes.Add(1)
			testMCPInitialize(w, req.ID, "")
		case "tools/list":
			if r.Header.Get("Mcp-Session-Id") != "" {
				t.Error("invented session ID for a stateless provider")
			}
			testMCPEnvelope(w, req.ID, map[string]any{"tools": []any{map[string]any{
				"name": "tools-for-" + bearer(r), "inputSchema": map[string]string{"type": "object"},
			}}})
		}
	})
	grant := "fixture-A"
	rpc.token = func(context.Context) (string, error) { return grant, nil }
	for _, next := range []string{"fixture-A", "fixture-B"} {
		grant = next
		got, err := rpc.tools(context.Background())
		if err != nil || len(got) != 1 || got[0].Name != "tools-for-"+next {
			t.Fatal("catalog was reused across authorizations")
		}
	}
	if initializes.Load() != 2 {
		t.Fatal("authorization change did not create a fresh session")
	}
}

func TestMCPSessionRotationStaysWithItsAuthorization(t *testing.T) {
	for _, expired := range []bool{false, true} {
		t.Run(fmt.Sprintf("expired=%v", expired), func(t *testing.T) {
			var grant atomic.Value
			grant.Store("account-A")
			oldStarted, releaseOld := make(chan struct{}), make(chan struct{})
			var release sync.Once
			t.Cleanup(func() { release.Do(func() { close(releaseOld) }) })
			var initializes atomic.Int64
			rpc := testRPC(t, func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					ID     uint64
					Method string
					Params struct{ Name string }
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				session := bearer(r) + "-session"
				switch req.Method {
				case "initialize":
					initializes.Add(1)
					if r.Header.Get("Mcp-Session-Id") != "" {
						t.Error("new authorization received the previous session ID")
					}
					testMCPInitialize(w, req.ID, session)
				case "notifications/initialized":
					if r.Header.Get("Mcp-Session-Id") != session {
						t.Error("notification not bound to its authorization")
					}
					w.WriteHeader(http.StatusAccepted)
				case "tools/call":
					if req.Params.Name == "after" {
						session += "-rotated"
					}
					if r.Header.Get("Mcp-Session-Id") != session {
						t.Error("tool used the wrong session after an overlapping authorization change")
					}
					if req.Params.Name == "old" {
						close(oldStarted)
						select {
						case <-releaseOld:
						case <-r.Context().Done():
							return
						}
						if expired {
							w.WriteHeader(http.StatusNotFound)
							return
						}
					}
					w.Header().Set("Mcp-Session-Id", session+"-rotated")
					testMCPEnvelope(w, req.ID, map[string]any{"content": []any{}})
				}
			})
			rpc.token = func(context.Context) (string, error) { return grant.Load().(string), nil }
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			oldResult := make(chan error, 1)
			go func() {
				_, err := rpc.call(ctx, "old", nil, true)
				oldResult <- err
			}()
			select {
			case <-oldStarted:
			case <-ctx.Done():
				t.Fatal("first authorization did not reach its tool")
			}
			grant.Store("account-B")
			if _, err := rpc.call(ctx, "new", nil, false); err != nil {
				t.Fatal(err)
			}
			release.Do(func() { close(releaseOld) })
			if err := <-oldResult; expired {
				if !errors.Is(err, errMCPSessionLost) {
					t.Fatal("old authorization did not report its expired session", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if _, err := rpc.call(ctx, "after", nil, false); err != nil {
				t.Fatal(err)
			}
			if initializes.Load() != 2 {
				t.Fatal("expected one complete handshake for each authorization", initializes.Load())
			}
		})
	}
}

func TestMCPInitializedFailureStopsBeforeSubmission(t *testing.T) {
	var calls, notifications atomic.Int64
	rpc := testRPC(t, func(w http.ResponseWriter, r *http.Request) {
		var req map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		var method string
		_ = json.Unmarshal(req["method"], &method)
		switch method {
		case "initialize":
			var id uint64
			_ = json.Unmarshal(req["id"], &id)
			testMCPInitialize(w, id, "pending-session")
		case "notifications/initialized":
			notifications.Add(1)
			if req["id"] != nil || string(req["params"]) != "{}" || r.Header.Get("Mcp-Session-Id") != "pending-session" {
				t.Error("initialized must be an ID-less notification with the negotiated session")
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		case "tools/call":
			calls.Add(1)
			t.Error("submitted before initialized succeeded")
		}
	})
	_, err := rpc.call(context.Background(), "generate_video", nil, true)
	var upstream *UpstreamError
	if !errors.As(err, &upstream) || upstream.Uncertain || calls.Load() != 0 || notifications.Load() != 1 {
		t.Fatal("failed handshake crossed the submission boundary", err)
	}
}

func TestMCPInvalidSessionCannotBeUsedOrReplaySubmission(t *testing.T) {
	for _, phase := range []string{"initialize", "tools/call"} {
		t.Run(phase, func(t *testing.T) {
			var calls atomic.Int64
			rpc := testRPC(t, func(w http.ResponseWriter, r *http.Request) {
				var req mcpRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				switch req.Method {
				case "initialize":
					session := "valid-session"
					if phase == req.Method {
						session = "invalid session with spaces"
					}
					testMCPInitialize(w, req.ID, session)
				case "notifications/initialized":
					w.WriteHeader(http.StatusAccepted)
				case "tools/call":
					calls.Add(1)
					w.Header().Set("Mcp-Session-Id", "invalid session with spaces")
					testMCPEnvelope(w, req.ID, map[string]any{"content": []any{}})
				}
			})
			_, err := rpc.call(context.Background(), "generate_video", nil, true)
			var upstream *UpstreamError
			wantCalls := int64(0)
			if phase == "tools/call" {
				wantCalls = 1
			}
			if !errors.As(err, &upstream) || upstream.Uncertain != (wantCalls == 1) || calls.Load() != wantCalls {
				t.Fatal("invalid session mishandled at submission boundary", err, calls.Load())
			}
		})
	}
}
