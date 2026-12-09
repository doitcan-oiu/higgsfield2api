package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

type toolFixture struct {
	t       *testing.T
	catalog []mcpTool
	answers map[string][]string
	onCall  func(string, map[string]any)
	onTools func()
}

func (f *toolFixture) tools(context.Context) ([]mcpTool, error) {
	if f.onTools != nil {
		f.onTools()
	}
	return f.catalog, nil
}
func (f *toolFixture) call(_ context.Context, name string, args map[string]any, submit bool) (mcpResult, error) {
	f.t.Helper()
	if submit != (name == "generate_video" || name == "generate_image") {
		f.t.Fatalf("wrong submission classification for %s", name)
	}
	if f.onCall != nil {
		f.onCall(name, args)
	}
	responses := f.answers[name]
	if len(responses) == 0 {
		f.t.Fatalf("unexpected tool call %s", name)
	}
	f.answers[name] = responses[1:]
	return mcpResult{Content: []mcpContent{{Type: "text", Text: responses[0]}}}, nil
}

func mcpFixture(t *testing.T, plan, paramType string) (*mcpEngine, *toolFixture) {
	t.Helper()
	e := newMCPEngine(Account{Home: t.TempDir()})
	if err := e.auth.save("credentials.json", map[string]string{}); err != nil {
		t.Fatal(err)
	}
	f := &toolFixture{t: t, answers: map[string][]string{"list_workspaces": {`{"workspaces":[{"id":"workspace-1","name":"My workspace","is_selected":true}]}`}, "balance": {`{"plan":"` + plan + `","credits":0}`}}}
	for _, name := range []string{"list_workspaces", "select_workspace", "balance", "media_upload", "media_confirm", "generate_video", "generate_image", "job_status"} {
		schema := `{"type":"object"}`
		if name == "generate_video" || name == "generate_image" {
			params := `{"type":"object","properties":{"use_unlim":{"type":"boolean"}}}`
			if paramType == "string" {
				params = `{"type":"string","contentMediaType":"application/json","contentSchema":` + params + `}`
			}
			schema = `{"type":"object","properties":{"params":` + params + `},"required":["params"]}`
		}
		f.catalog = append(f.catalog, mcpTool{Name: name, InputSchema: json.RawMessage(schema)})
	}
	e.rpc = f
	return e, f
}

func TestMCPAdapterBillingAndReceipts(t *testing.T) {
	cases := []struct {
		name, plan, encoding string
		trialOnly            bool
		answers              []string
		billing              []bool
		status               int
		uncertain            bool
	}{
		{"plus", "PLUS", "object", false, []string{`{"results":[{"id":"job-123"}]}`}, []bool{false}, 0, false},
		{"confirmed trial", "MCP Free Trial", "object", true, []string{`{"job_id":"job-123"}`}, []bool{true}, 0, false},
		{"unknown plan", "Beta", "object", false, nil, nil, 403, false},
		{"unconfirmed Free", "Free", "object", false, nil, nil, 403, false},
		{"trial reservation now paid", "Plus", "object", true, nil, nil, 403, false},
		{"choice without receipt", "Ultra", "object", false, []string{`{"unlim_choice":{"required":true}}`}, []bool{false}, 502, true},
		{"credit quote on trial", "MCP Free Trial", "object", true, []string{`{"unlim_choice":{"required":true,"credits":35}}`}, []bool{true}, 502, true},
		{"invalid choice", "Ultra", "object", false, []string{`{"unlim_choice":0}`}, []bool{false}, 502, true},
		{"conflicting receipt", "Ultra", "object", false, []string{`{"job_id":"first","results":[{"id":"second"}]}`}, []bool{false}, 502, true},
		{"multiple top-level receipts", "Ultra", "object", false, []string{`{"job_id":"first","job_ids":["first","second"]}`}, []bool{false}, 502, true},
		{"ambiguous receipt", "Ultra", "object", false, []string{`{"results":[{"id":"bad id"}],"unlim_choice":true}`}, []bool{false}, 502, true},
		{"ambiguous multiple", "Ultra", "object", false, []string{`{"results":[{"id":"job-1"},{"id":"job-2"}],"unlim_choice":true}`}, []bool{false}, 502, true},
		{"lost receipt", "Ultra", "object", false, []string{`{"message":"no receipt"}`}, []bool{false}, 502, true},
		{"pinned on warning", "Ultra", "object", false, []string{`{"unlim_choice":true,"error":"warning","results":[{"id":"job-123"}]}`}, []bool{false}, 0, false},
		{"no purchase recovery", "MCP Free Trial", "object", false, []string{`{"recovery_tool":"show_plans_and_credits","monetization_intent":"upgrade"}`}, []bool{true}, 403, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, f := mcpFixture(t, tc.plan, tc.encoding)
			f.answers["generate_video"] = tc.answers
			seen := 0
			f.onCall = func(name string, args map[string]any) {
				if name != "generate_video" {
					return
				}
				if seen >= len(tc.billing) {
					t.Fatal("unexpected generation retry")
				}
				p, ok := args["params"].(map[string]any)
				if !ok || len(args) != 1 {
					t.Fatal("generation lost object-valued params wrapper", args)
				}
				use, found := p["use_unlim"]
				if !found || use != tc.billing[seen] {
					t.Fatalf("attempt %d use_unlim=%v", seen, use)
				}
				if p["model"] != "seedance_2_5" || p["resolution"] != "480p" || p["aspect_ratio"] != "16:9" || p["mode"] != "t2v" || p["count"] != 1 || p["generate_audio"] != true || p["bitrate_mode"] != "standard" {
					t.Fatalf("unexpected model parameters %#v", p)
				}
				seen++
			}
			id, err := e.Create(context.Background(), Account{}, GenerateRequest{Prompt: "wave", Model: "seedance_2_5", Size: "854x480", Seconds: "5", TrialOnly: tc.trialOnly})
			if seen != len(tc.billing) {
				t.Fatalf("%d attempts, expected %d", seen, len(tc.billing))
			}
			if tc.status == 0 {
				if err != nil || id != "job-123" {
					t.Fatalf("%q %v", id, err)
				}
				return
			}
			var up *UpstreamError
			if !errors.As(err, &up) || up.Status != tc.status || up.Uncertain != tc.uncertain || id != "" {
				t.Fatalf("%q %#v", id, err)
			}
		})
	}
}

func TestMCPAdapterAccountReadiness(t *testing.T) {
	e, f := mcpFixture(t, "Free", "object")
	f.answers["list_workspaces"] = []string{`{"workspaces":[{"id":"ws","is_selected":false}]}`, `{"workspaces":[{"id":"ws","is_selected":true,"plan":"Free","mcp_trial":{"active":true,"expires_at":"2099-01-01T00:00:00Z"}}]}`}
	f.answers["select_workspace"] = []string{`{"success":true}`}
	f.answers["balance"] = []string{`{"error":"insufficient credits"}`}
	info, err := e.inspect(context.Background())
	if err != nil || info.Status != "ready" || info.WorkspaceID != "ws" || !info.MCPTrial || info.Credits != nil || info.TrialExpiresAt == 0 {
		t.Fatalf("account=%+v err=%v", info, err)
	}
	f.answers["list_workspaces"] = []string{`{"workspaces":[{"id":"first"},{"id":"second"}]}`}
	info, err = e.inspect(context.Background())
	if err != nil || info.Status != "workspace_required" || len(info.Workspaces) != 2 {
		t.Fatalf("account=%+v err=%v", info, err)
	}
	f.answers["list_workspaces"] = []string{`{"error":"not authenticated"}`}
	info, err = e.inspect(context.Background())
	if err != nil || info.Status != "login_required" || !info.Configured {
		t.Fatalf("account=%+v err=%v", info, err)
	}
	f.answers["list_workspaces"] = []string{`{"workspaces":[{"id":"ws","is_selected":true,"plan":"Free","mcp_trial":{"status":"active","expires_at":"2020-01-01T00:00:00Z"}}]}`}
	f.answers["balance"] = []string{`{"credits":0}`}
	_, err = e.Create(context.Background(), Account{}, GenerateRequest{Model: "seedance_2_0", Prompt: "wave", Size: "1280x720", Seconds: "5", TrialOnly: true})
	var up *UpstreamError
	if !errors.As(err, &up) || up.Status != 403 || up.Uncertain {
		t.Fatalf("expired enrollment: %v", err)
	}
}

func TestMCPImageInvalidArgument(t *testing.T) {
	engine, fixture := mcpFixture(t, "Plus", "object")
	fixture.answers["generate_image"] = []string{
		`{"error":"size 2048x2048 exceeds the 1k resolution tier","error_code":"INVALID_ARGUMENT"}`,
		`{"error_code":"INVALID_ARGUMENT","job_id":"job-123"}`,
	}
	params := map[string]any{"model": "gpt_image_2_6", "size": "2048x2048"}
	id, err := engine.submitGeneration(context.Background(), "generate_image", params, false)
	var failure *UpstreamError
	if id != "" || !errors.As(err, &failure) || failure.Status != http.StatusBadRequest || failure.Uncertain || failure.Message != "图片尺寸超过所选分辨率档位，请检查 size 和 resolution。" {
		t.Fatalf("unexpected invalid argument response: id=%q err=%+v", id, failure)
	}
	id, err = engine.submitGeneration(context.Background(), "generate_image", params, false)
	if id != "job-123" || err != nil {
		t.Fatalf("lost receipt accompanying INVALID_ARGUMENT: id=%q err=%v", id, err)
	}
}

func TestMCPImageValidationErrorEnvelopes(t *testing.T) {
	for _, tc := range []struct {
		name, structured, text string
		status                 int
	}{
		{"nested code", `{"error":{"code":"INVALID_ARGUMENT","message":"bad quality"}}`, "", 400},
		{"error string", `{"error":"INVALID_ARGUMENT"}`, "", 400},
		{"separate JSON error", `{"error":"tool failed"}`, `{"error":{"code":-32602}}`, 400},
		{"SDK text", `{"error":"tool failed"}`, "Input validation error: quality is not an allowed value", 400},
		{"echoed code", `{"error":"tool failed","params":{"prompt":"INVALID_ARGUMENT"}}`, "", 502},
		{"output validation", `{"error":"tool failed"}`, "Output validation error: missing result", 502},
		{"conflicting receipts", `{"error":{"code":"INVALID_ARGUMENT"},"job_id":"a"}`, `{"job_id":"b"}`, 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, fixture := mcpFixture(t, "Plus", "object")
			rpc := &refusalRPC{toolFixture: fixture, reply: mcpResult{StructuredContent: json.RawMessage(tc.structured), IsError: true}}
			if tc.text != "" {
				rpc.reply.Content = []mcpContent{{Type: "text", Text: tc.text}}
			}
			engine.rpc = rpc
			_, err := engine.submitGeneration(context.Background(), "generate_image", map[string]any{"model": "gpt_image_2_6", "quality": "high"}, false)
			var failure *UpstreamError
			if !errors.As(err, &failure) || failure.Status != tc.status || failure.Uncertain != (tc.status == 502) || rpc.calls != 1 {
				t.Fatalf("unexpected submission outcome: calls=%d err=%+v", rpc.calls, failure)
			}
		})
	}
}

type assetTransport func(*http.Request) (*http.Response, error)

func (f assetTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMCPAdapterReferenceAndStatus(t *testing.T) {
	e, f := mcpFixture(t, "Plus", "object")
	f.answers["media_upload"] = []string{`{"uploads":[{"method":"PUT","content_type":"image/png","media_id":"media1","upload_url":"https://example.s3.us-west-2.amazonaws.com/asset?signature=123"}]}`}
	f.answers["media_confirm"] = []string{`{"results":[{"media_id":"media1"}]}`}
	f.answers["generate_video"] = []string{`{"results":[{"id":"job-123"}]}`}
	data := []byte("\x89PNG\r\n\x1a\nrefpng")
	path := filepath.Join(t.TempDir(), "reference")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	proxyRoute := "http://proxy.example:1080"
	ctx := context.WithValue(context.Background(), upstreamProxyKey{}, proxyRoute)
	transmitted := false
	e.uploadClient = func(c context.Context) (*http.Client, error) {
		if c.Value(upstreamProxyKey{}) != proxyRoute {
			t.Fatal("upload lost account proxy")
		}
		return &http.Client{Transport: assetTransport(func(r *http.Request) (*http.Response, error) {
			b, err := io.ReadAll(r.Body)
			if err != nil || !bytes.Equal(b, data) || r.Method != "PUT" || r.Header.Get("Content-Type") != "image/png" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
				t.Fatalf("bad signed upload: %v %s", err, r.Method)
			}
			transmitted = true
			return &http.Response{StatusCode: 204, Body: http.NoBody, Header: make(http.Header)}, nil
		})}, nil
	}
	f.onCall = func(name string, args map[string]any) {
		switch name {
		case "media_upload":
			files, ok := args["files"].([]map[string]string)
			if !ok || len(args) != 1 || len(files) != 1 || files[0]["filename"] != "reference.png" || files[0]["content_type"] != "image/png" {
				t.Fatal("incorrect upload request", args)
			}
		case "media_confirm":
			ids, ok := args["media_ids"].([]string)
			if !transmitted || !ok || len(args) != 2 || args["type"] != "image" || len(ids) != 1 || ids[0] != "media1" {
				t.Fatal("unconfirmed upload")
			}
		case "generate_video":
			p := args["params"].(map[string]any)
			media := p["medias"].([]map[string]string)
			if p["mode"] != "omni_reference" || media[0]["value"] != "media1" || media[0]["role"] != "start_image" {
				t.Fatal("incorrect reference")
			}
		case "job_status":
			if args["jobId"] != "job-123" || args["sync"] != true || args["raw_data"] != true || len(args) != 3 {
				t.Fatal("incorrect status request", args)
			}
		}
	}
	id, err := e.Create(ctx, Account{}, GenerateRequest{Prompt: "wave", Model: "seedance_2_5", Size: "720x1280", Seconds: "5", ReferencePath: path})
	if err != nil || id != "job-123" {
		t.Fatalf("%s %v", id, err)
	}
	f.answers["job_status"] = []string{`{"generation":{"id":"job-123","status":"completed","results":{"rawUrl":"https://media.higgsfield.ai/file.mp4"}}}`, `{"generation":{"id":"other-job","status":"queued"}}`}
	job, err := e.Get(ctx, Account{}, id)
	if err != nil || job.Status != "completed" || job.Progress != 100 || job.ResultURL != "https://media.higgsfield.ai/file.mp4" {
		t.Fatalf("%+v %v", job, err)
	}
	if _, err := e.Get(ctx, Account{}, id); err == nil {
		t.Fatal("accepted another job's status")
	}
	for _, u := range []string{"https://127.0.0.1/img", "http://s3.amazonaws.com/img", "https://s3.amazonaws.com.example.com/img", "https://higgsfield.ai:322/img", "https://user@higgsfield.ai/x"} {
		if _, allowed := signedUploadURL(u); allowed {
			t.Fatalf("allowed untrusted destination %q", u)
		}
	}
}

func TestMCPAdapterKeepsDesktopRequestWithoutCatalog(t *testing.T) {
	for _, schema := range []string{
		`{"type":"object","properties":{"params":{"type":"object"}}}`,
		`{"type":"object","properties":{"model":{"type":"string"}}}`,
		`{"type":"object","properties":{"params":{"type":"string"}}}`,
		`{"type":"object","properties":{"payload":{"type":"object"}},"additionalProperties":false}`,
		`not JSON`,
	} {
		e, f := mcpFixture(t, "Plus", "object")
		f.catalog = []mcpTool{{Name: "generate_video", InputSchema: json.RawMessage(schema)}}
		f.onTools = func() { t.Fatal("tool call unexpectedly queried the catalog") }
		f.answers["generate_video"] = []string{`{"job_id":"job1"}`}
		f.onCall = func(name string, args map[string]any) {
			params, ok := args["params"].(map[string]any)
			if name != "generate_video" || !ok || len(args) != 1 || params["use_unlim"] != true || params["model"] != "seedance_2_0" || params["mode"] != "std" {
				t.Fatal("desktop request was changed", args)
			}
		}
		_, err := e.invokeChecked(context.Background(), "generate_video", map[string]any{"params": map[string]any{"model": "seedance_2_0", "mode": "std", "use_unlim": true}}, true, true)
		if err != nil {
			t.Fatal("catalog blocked desktop request", err)
		}
	}
}

func TestMCPAdapterUnlimitedRequiresExplicitOptIn(t *testing.T) {
	for _, args := range []map[string]any{
		{},
		{"params": map[string]any{"model": "seedance_2_0"}},
		{"params": map[string]any{"model": "seedance_2_0", "use_unlim": false}},
		{"params": map[string]any{"model": "seedance_2_0", "use_unlim": "true"}},
	} {
		e, f := mcpFixture(t, "Plus", "object")
		f.onTools = func() { t.Fatal("invalid request unexpectedly queried the catalog") }
		f.onCall = func(string, map[string]any) { t.Fatal("invalid request reached upstream") }
		_, err := e.invokeChecked(context.Background(), "generate_video", args, true, true)
		var up *UpstreamError
		if !errors.As(err, &up) || !up.BeforeGeneration || !up.UnlimitedRejected || up.Uncertain {
			t.Fatal("expected rejection before generation", err)
		}
	}
}

func TestMCPAdapterRawJobStatus(t *testing.T) {
	for _, tc := range []struct {
		name, response, status, url string
		credits                     float64
		invalid                     bool
	}{
		{"raw generation", `{"raw_data":{"generation":{"id":"job-1","status":"completed","result_url":"https://media.higgsfield.ai/full.mp4","min_result_url":"https://media.higgsfield.ai/min.mp4","payment":{"credits":3}}}}`, "completed", "https://media.higgsfield.ai/full.mp4", 3, false},
		{"raw direct", `{"raw_data":{"id":"job-1","status":"completed","min_result_url":"https://media.higgsfield.ai/min.mp4"}}`, "completed", "https://media.higgsfield.ai/min.mp4", 0, false},
		{"generation", `{"generation":{"id":"job-1","status":"completed","results":{"rawUrl":"https://media.higgsfield.ai/full.mp4"}}}`, "completed", "https://media.higgsfield.ai/full.mp4", 0, false},
		{"direct", `{"id":"job-1","status":"queued"}`, "queued", "", 0, false},
		{"other job", `{"raw_data":{"generation":{"id":"other-job","status":"queued"}}}`, "", "", 0, true},
		{"unsafe result", `{"raw_data":{"status":"completed","min_result_url":"http://media.higgsfield.ai/min.mp4"}}`, "", "", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, f := mcpFixture(t, "Plus", "object")
			f.answers["job_status"] = []string{tc.response}
			job, err := e.Get(context.Background(), Account{}, "job-1")
			if tc.invalid {
				if err == nil {
					t.Fatal("invalid upstream status accepted", job)
				}
				return
			}
			if err != nil || job.Status != tc.status || job.ResultURL != tc.url {
				t.Fatal("unexpected upstream status", job, err)
			}
			if tc.credits != 0 && (job.CreditsUsed == nil || *job.CreditsUsed != tc.credits) {
				t.Fatal("lost generation payment", job)
			}
		})
	}
}

func TestMCPAdapterRejectedJobIsTerminal(t *testing.T) {
	for _, response := range []string{
		`{"generation":{"id":"rejected-job","status":"rejected","payment":{"source":"unlim","credits":0}}}`,
		`{"raw_data":{"generation":{"id":"rejected-job","status":"rejected","payment":{"source":"unlim","credits":0}}}}`,
	} {
		e, f := mcpFixture(t, "Plus", "object")
		f.answers["job_status"] = []string{response}
		job, err := e.Get(context.Background(), Account{}, "rejected-job")
		if err != nil || job.Status != "failed" || job.Error == "" || job.ResultURL != "" {
			t.Fatalf("rejected generation must finish without a result URL: %+v, %v", job, err)
		}
		if job.CreditsUsed == nil || *job.CreditsUsed != 0 {
			t.Fatalf("rejected generation lost its confirmed zero charge: %+v", job)
		}
	}
}

func TestMCPAdapterUploadResultEnvelopes(t *testing.T) {
	for _, tc := range []struct {
		name, upload, confirm string
		status                int
		invalid               bool
	}{
		{"nested target", `{"data":{"uploads":[{"media_id":"image-ref","upload_url":"https://storage.googleapis.com/example/ref.png"}]}}`, `{"success":true}`, 204, false},
		{"direct target", `{"media_id":"image-ref","url":"https://storage.googleapis.com/example/ref.png"}`, `Upload confirmed`, 200, false},
		{"confirm denied", `{"media_id":"image-ref","upload_url":"https://storage.googleapis.com/example/ref.png"}`, `{"error":"invalid media"}`, 200, true},
		{"confirmation failed", `{"media_id":"image-ref","upload_url":"https://storage.googleapis.com/example/ref.png"}`, `{"results":[{"media_id":"image-ref","status":"failed"}]}`, 200, true},
		{"upload failed", `{"media_id":"image-ref","upload_url":"https://storage.googleapis.com/example/ref.png"}`, "", 403, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, f := mcpFixture(t, "Plus", "object")
			f.answers["media_upload"] = []string{tc.upload}
			f.answers["media_confirm"] = []string{tc.confirm}
			e.uploadClient = func(context.Context) (*http.Client, error) {
				return &http.Client{Transport: assetTransport(func(r *http.Request) (*http.Response, error) {
					ua, suppressed := r.Header["User-Agent"]
					if r.Method != http.MethodPut || r.Header.Get("Content-Type") != "image/png" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || !suppressed || len(ua) != 1 || ua[0] != "" {
						t.Fatal("incorrect signed upload headers", r.Header)
					}
					return &http.Response{StatusCode: tc.status, Body: http.NoBody}, nil
				})}, nil
			}
			id, err := e.uploadImage(context.Background(), []byte("\x89PNG\r\n\x1a\nreference"))
			if tc.invalid {
				if err == nil || id != "" {
					t.Fatal("failed upload was accepted", id, err)
				}
				return
			}
			if err != nil || id != "image-ref" {
				t.Fatal("upload failed", id, err)
			}
		})
	}
}

func TestMCPAdapterTrialEvidence(t *testing.T) {
	for _, raw := range []string{`{"plan":"Free","credits":100}`, `{"free_trial":{"status":"offered"}}`, `{"mcp_trial":{"active":true,"status":"converted"}}`, `{"mcp_trial":{"active":true,"expires_at":"unrecognized"}}`, `{"subscription":{"mcp_trial":{"active":false,"status":"active"}}}`} {
		var o toolObject
		if err := json.Unmarshal([]byte(raw), &o); err != nil {
			t.Fatal(err)
		}
		if active, _ := trialDetails(o); active {
			t.Fatalf("unsupported trial evidence: %s", raw)
		}
	}
}

func TestMCPAdapterWorkspacePinAndRevokedTrial(t *testing.T) {
	e, f := mcpFixture(t, "Plus", "object")
	req := GenerateRequest{Model: "seedance_2_0", Size: "1280x720", Seconds: "5", Prompt: "a wave", ExpectedWorkspace: "ws-old"}
	_, err := e.Create(context.Background(), Account{}, req)
	var up *UpstreamError
	if !errors.As(err, &up) || up.Status != 409 || up.Uncertain {
		t.Fatalf("unexpected workspace change: %v", err)
	}
	f.answers["list_workspaces"] = []string{`{"workspaces":[{"id":"workspace-1","is_selected":true,"mcp_trial":{"active":true}}]}`}
	f.answers["balance"] = []string{`{"plan":"Plus","subscription":{"mcp_trial":{"status":"converted"}}}`}
	req.ExpectedWorkspace = "workspace-1"
	req.TrialOnly = true
	_, err = e.Create(context.Background(), Account{}, req)
	if !errors.As(err, &up) || up.Status != 403 || up.Uncertain {
		t.Fatalf("accepted converted subscription: %v", err)
	}
}

func TestMCPStatusChoosesBestAvailableResult(t *testing.T) {
	for _, tc := range []struct{ name, fields, want string }{
		{"original before preview", `"results":{"rawUrl":"https://media.example/full.png"}`, "full.png"},
		{"preview alone", `"results":{}`, "preview.png"},
		{"invalid original", `"results":{"rawUrl":"missing-scheme"}`, "preview.png"},
		{"top level full result", `"result_url":"https://media.example/final.png","results":{"rawUrl":"https://media.example/full.png"}`, "final.png"},
		{"EXR before ordinary result", `"result_url":"https://media.example/input.mp4","results":{"exrUrl":"https://media.example/render.zip"}`, "render.zip"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, fixture := mcpFixture(t, "Plus", "object")
			fixture.answers["job_status"] = []string{`{"generation":{"id":"up-1","status":"completed","min_result_url":"https://media.example/preview.png",` + tc.fields + `}}`}
			state, err := e.Get(t.Context(), Account{}, "up-1")
			if err != nil || state.ResultURL != "https://media.example/"+tc.want {
				t.Fatalf("result URL = %q, error = %v", state.ResultURL, err)
			}
		})
	}
}
