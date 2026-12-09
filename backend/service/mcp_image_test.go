package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNativeMCPImageWorker(t *testing.T) {
	// Exercise the real account worker route, including its per-account auth.
	ctx := context.Background()
	e, f := mcpFixture(t, "MCP Free Trial", "object")
	f.answers["generate_image"] = []string{`{"results":[{"id":"image-up-1"}]}`}
	f.answers["job_status"] = []string{`{"generation":{"id":"image-up-1","status":"completed","results":{"rawUrl":"https://media.higgsfield.ai/generation.png"}}}`}
	f.onCall = func(name string, args map[string]any) {
		if name == "generate_image" {
			p, ok := args["params"].(map[string]any)
			if !ok || len(args) != 1 || p["model"] != "gpt_image_2" || p["prompt"] != "雪山" || p["aspect_ratio"] != "3:2" || p["resolution"] != nil || p["count"] != 1 || p["quality"] != nil || p["use_unlim"] != true {
				t.Fatalf("unexpected image generation fields: %+v", p)
			}
		}
	}
	account := Account{ID: "a"}
	server := httptest.NewServer(newWorkerHandler(e, account, "internal-token", &workerAccounts{auth: e.auth, provider: e}))
	defer server.Close()
	worker := remote{account: account.ID, address: server.URL, token: "internal-token", client: workerClient()}
	var reply struct{ ID string }
	p := imageWorkerInput{imageInput: imageInput{Model: "gpt-image-2", Prompt: "雪山", Size: "1536x1024"}, TrialOnly: true, ExpectedWorkspace: "workspace-1"}
	err := worker.call(ctx, "POST", "/internal/images", p, &reply)
	if err != nil || reply.ID != "image-up-1" {
		t.Fatalf("image creation: %q, %v", reply.ID, err)
	}
	state, err := worker.status(ctx, reply.ID)
	if err != nil || state.Status != "completed" || state.ResultURL != "https://media.higgsfield.ai/generation.png" {
		t.Fatalf("image status: %+v %v", state, err)
	}
}

func TestNativeImageWorkerPreservesIntegerSeed(t *testing.T) {
	e, f := mcpFixture(t, "Plus", "object")
	f.answers["generate_image"] = []string{`{"job_id":"native-image"}`}
	f.onCall = func(name string, args map[string]any) {
		if name != "generate_image" {
			return
		}
		params := args["params"].(map[string]any)
		seed, ok := params["seed"].(json.Number)
		if !ok || seed.String() != "9007199254740993" {
			t.Errorf("seed changed across worker transport: %#v", params["seed"])
		}
		quality, ok := params["quality"].(json.Number)
		if !ok || quality.String() != "95" {
			t.Errorf("native quality changed: %#v", params["quality"])
		}
	}
	account := Account{ID: "a"}
	server := httptest.NewServer(newWorkerHandler(e, account, "internal-token", &workerAccounts{auth: e.auth, provider: e}))
	defer server.Close()
	worker := remote{account: account.ID, address: server.URL, token: "internal-token", client: workerClient()}
	var reply struct{ ID string }
	in := imageWorkerInput{imageInput: imageInput{Model: "native_image_model", Params: map[string]any{"seed": json.Number("9007199254740993"), "quality": 95}}}
	if err := worker.call(context.Background(), "POST", "/internal/images", in, &reply); err != nil || reply.ID != "native-image" {
		t.Fatalf("native image worker: id=%q err=%v", reply.ID, err)
	}
}

func TestNativeMCPImageBilling(t *testing.T) {
	for _, tc := range []struct {
		name, plan, quality, workspace, receipt string
		trial                                   bool
		status                                  int
		uncertain                               bool
	}{
		{"confirmed trial", "MCP Free Trial", "auto", "", "", false, 0, false},
		{"paid", "Plus", "high", "", "", false, 0, false},
		{"unverified Free", "Free", "medium", "", "", false, 403, false},
		{"no longer on trial", "Plus", "auto", "", "", true, 403, false},
		{"no matching trial quality", "MCP Free Trial", "high", "", "", true, 403, false},
		{"workspace moved", "Plus", "medium", "ws-other", "", false, 409, false},
		{"ambiguous receipt", "Plus", "medium", "", `{"job_ids":["x","y"]}`, false, 502, true},
		{"choice", "MCP Free Trial", "medium", "", `{"unlim_choice":{"required":true}}`, true, 502, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, f := mcpFixture(t, tc.plan, "object")
			req := imageWorkerInput{imageInput: imageInput{Prompt: "forest", Quality: tc.quality}, TrialOnly: tc.trial, ExpectedWorkspace: tc.workspace}
			if tc.status == 0 || tc.uncertain {
				result := tc.receipt
				if result == "" {
					result = `{"job_id":"new-image"}`
				}
				f.answers["generate_image"] = []string{result}
			}
			f.onCall = func(name string, args map[string]any) {
				if name == "generate_image" {
					params := args["params"].(map[string]any)
					if params["use_unlim"] != (tc.plan == "MCP Free Trial") {
						t.Fatal("incorrect billing source")
					}
					if tc.quality != "auto" && tc.quality != "" && params["quality"] != tc.quality {
						t.Fatal("explicit image quality was changed", params)
					}
				}
			}
			id, err := e.CreateImage(context.Background(), Account{}, req)
			if tc.status == 0 {
				if id != "new-image" || err != nil {
					t.Fatal(id, err)
				}
			} else {
				var up *UpstreamError
				if !errors.As(err, &up) || up.Status != tc.status || up.Uncertain != tc.uncertain || id != "" {
					t.Fatalf("id=%s err=%+v", id, err)
				}
			}
		})
	}
}

func TestNativeMCPImageEditUpload(t *testing.T) {
	e, f := mcpFixture(t, "Ultra", "object")
	f.answers["media_upload"] = []string{`{"uploads":[{"media_id":"image-ref","upload_url":"https://storage.googleapis.com/example/ref.jpg","content_type":"image/png","method":"PUT"}]}`}
	f.answers["media_confirm"] = []string{`{"results":[{"media_id":"image-ref"}]}`}
	f.answers["generate_image"] = []string{`{"job_id":"edited-image"}`}
	raw := []byte("\x89PNG\r\n\x1a\nreference")
	uploaded := false
	e.uploadClient = func(context.Context) (*http.Client, error) {
		return &http.Client{Transport: assetTransport(func(r *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(r.Body)
			if err != nil || r.Method != "PUT" || !bytes.Equal(body, raw) || r.Header.Get("Authorization") != "" {
				t.Fatal("incorrect reference upload")
			}
			uploaded = true
			return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
		})}, nil
	}
	f.onCall = func(name string, args map[string]any) {
		if name == "generate_image" {
			p := args["params"].(map[string]any)
			media := p["medias"].([]map[string]string)
			if !uploaded || len(media) != 1 || media[0]["role"] != "image" || media[0]["value"] != "image-ref" || p["quality"] != nil || p["model"] != "nano_banana_pro" {
				t.Fatal("incorrect reference edit parameters", p)
			}
		}
	}
	req := imageWorkerInput{imageInput: imageInput{Model: "nano_banana_pro", Prompt: "make it blue", Reference: raw}}
	if id, err := e.CreateImage(context.Background(), Account{}, req); id != "edited-image" || err != nil {
		t.Fatal(id, err)
	}
	e, _ = mcpFixture(t, "MCP Free Trial", "object")
	if _, err := e.CreateImage(context.Background(), Account{}, req); err == nil {
		t.Fatal("trial edit should be rejected before upload")
	}
}

func TestImageInputContract(t *testing.T) {
	for _, p := range []imageInput{
		{Prompt: "lake", Model: "bad model"}, {Prompt: "lake", Params: map[string]any{"use_unlim": true}},
		{Prompt: "lake", Size: "bad\x00size"}, {Prompt: "lake", Params: map[string]any{"count": 2}},
		{Prompt: "lake", Reference: []byte("not an image")}, {Prompt: "   "},
	} {
		if p.validate() == nil {
			t.Fatalf("unexpectedly accepted %+v", p)
		}
	}
	for name, canonical := range imageModels {
		p := imageInput{Prompt: "test", Model: name}
		if err := p.validate(); err != nil || p.Model != canonical || !mcpTrialImage(p) {
			t.Fatal(p.Model, err)
		}
	}
}
