package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// Exercise the OpenAI endpoint and both HTTP hops through a native MCP worker.
// Replaying the client request must not create another upstream job.
func TestVideoAPIWithNativeMCPWorker(t *testing.T) {
	system := newVideoSystem(t)
	a := Account{ID: "a", Home: t.TempDir()}
	e := newMCPEngine(a)
	if err := e.auth.save("credentials.json", mcpTokens{Access: "test-mcp-only"}); err != nil {
		t.Fatal(err)
	}
	var generations atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if bearer(r) != "test-mcp-only" {
			t.Error("unexpected upstream credential")
			w.WriteHeader(401)
			return
		}
		var req struct {
			ID     uint64
			Method string
			Params struct {
				Name      string
				Arguments map[string]json.RawMessage
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		switch req.Method {
		case "initialize":
			testMCPInitialize(w, req.ID, "e2e-session")
		case "notifications/initialized":
			w.WriteHeader(202)
		case "tools/list":
			var items []map[string]any
			for _, name := range []string{"list_workspaces", "balance", "generate_video", "job_status"} {
				items = append(items, map[string]any{"name": name, "inputSchema": map[string]any{"type": "object"}})
			}
			testMCPEnvelope(w, req.ID, map[string]any{"tools": items})
		case "tools/call":
			var result any
			switch req.Params.Name {
			case "list_workspaces":
				result = map[string]any{"workspaces": []map[string]any{{"id": "ws-a", "is_selected": true, "plan_type": "plus"}}}
			case "balance":
				result = map[string]any{"plan_type": "plus", "credits": 20}
			case "generate_video":
				var p map[string]any
				if err := json.Unmarshal(req.Params.Arguments["params"], &p); err != nil || p["model"] != "seedance_2_5" || p["prompt"] != "安静的湖泊" {
					t.Error("OpenAI input did not reach MCP generate_video")
				}
				generations.Add(1)
				result = map[string]any{"results": []map[string]any{{"id": "mcp-job-A"}}}
			case "job_status":
				if string(req.Params.Arguments["jobId"]) != `"mcp-job-A"` {
					t.Error("unexpected polling ID")
				}
				result = map[string]any{"generation": map[string]any{"id": "mcp-job-A", "status": "completed", "results": map[string]any{"rawUrl": "https://media.example/clip.mp4"}}}
			default:
				t.Errorf("unexpected tool %s", req.Params.Name)
				w.WriteHeader(400)
				return
			}
			testMCPEnvelope(w, req.ID, map[string]any{"content": []any{}, "structuredContent": result})
		default:
			t.Errorf("unexpected MCP method %s", req.Method)
			w.WriteHeader(400)
		}
	}))
	defer upstream.Close()
	e.rpc.(*mcpRPC).endpoint = upstream.URL
	worker := httptest.NewServer(newWorkerHandler(e, a, "private-worker-token", &workerAccounts{provider: e, auth: e.auth}))
	defer worker.Close()
	system.g.workers["a"] = remote{address: worker.URL, token: "private-worker-token", account: "a", client: workerClient()}
	body := `{"seconds":"4","prompt":"安静的湖泊"}`
	create := system.postJSON("owner-key", "native-mcp", body, 200)
	loc := create.header.Get("Location")
	if loc == "" || loc != system.postJSON("owner-key", "native-mcp", body, 200).header.Get("Location") || generations.Load() != 1 {
		t.Fatal("duplicate or missing generation")
	}
	j, err := system.g.store.Get(context.Background(), "owner", strings.TrimPrefix(loc, "/v1/videos/"))
	if err != nil || j.AccountID != "a" || j.UpstreamID != "mcp-job-A" {
		t.Fatal("wrong upstream job binding", err)
	}
	if err = system.g.refresh(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if res := system.request("GET", loc, "owner-key", nil, nil, 200); !bytes.Contains(res.body, []byte(`"status":"completed"`)) {
		t.Fatal("job did not complete")
	}
	clip := nativeTestMP4("isom", 4)
	system.g.media = &http.Client{Transport: mediaTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://media.example/clip.mp4" || r.Header.Get("Authorization") != "" {
			t.Error("incorrect media request")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"video/mp4"}}, Body: io.NopCloser(bytes.NewReader(clip))}, nil
	})}
	if res := system.request("GET", loc+"/content", "owner-key", nil, nil, 200); !bytes.Equal(res.body, clip) {
		t.Fatal("video content mismatch")
	}
}
