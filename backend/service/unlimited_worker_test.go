package service

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
)

func TestSeedance25UnlimitedResolution(t *testing.T) {
	for _, tc := range []struct {
		name, size, seconds, resolution, ratio string
		strict, reference, allowed             bool
	}{
		{"strict landscape", "1280x720", "4", "720p", "16:9", true, false, true},
		{"strict portrait", "720x1280", "30", "720p", "9:16", true, false, true},
		{"strict 480p", "480x854", "15", "480p", "9:16", true, false, true},
		{"automatic 480p", "854x480", "6", "480p", "16:9", false, false, true},
		{"automatic 720p", "1280x720", "6", "720p", "16:9", false, false, true},
		{"automatic legacy reference", "1280x720", "4", "", "", false, true, false},
		{"strict 1080p", "1920x1080", "4", "1080p", "16:9", true, false, true},
		{"strict short", "1280x720", "3", "720p", "16:9", true, false, true},
		{"strict long", "720x1280", "31", "720p", "9:16", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			available := true
			account := accountInfo{Status: "ready", MCPTrial: true, MCPUnlimAvailable: &available}
			g := gateway{registry: &accountRegistry{cache: map[string]readinessCache{"trial": {info: account}}}}
			in := input{Model: "seedance_2_5", Size: tc.size, Seconds: tc.seconds, Prompt: "lake", UnlimitedOnly: tc.strict}
			req := GenerateRequest{Model: in.Model, Size: in.Size, Seconds: in.Seconds, Prompt: in.Prompt, UnlimitedOnly: in.UnlimitedOnly}
			if tc.reference {
				in.Reference = []byte("reference")
				req.ReferencePath = "reference"
			}
			tiers := g.generationAccounts(project{ID: "pool", Accounts: []string{"trial"}}, in)
			if (len(tiers.trial) == 1) != tc.allowed || len(tiers.regular) != 0 {
				t.Fatal("unexpected trial account selection", tiers)
			}
			engine, f := mcpFixture(t, "MCP Free Trial", "object")
			for i, tool := range f.catalog {
				if tool.Name == "generate_video" {
					f.catalog[i].InputSchema = json.RawMessage(`{"type":"object","properties":{"params":{"type":"object","properties":{"use_unlim":{"type":"boolean"}}}}}`)
				}
			}
			calls := 0
			if tc.allowed {
				f.answers["generate_video"] = []string{`{"job_id":"strict-job"}`}
			}
			f.onCall = func(name string, args map[string]any) {
				if name != "generate_video" {
					return
				}
				calls++
				params := args["params"].(map[string]any)
				duration, _ := strconv.Atoi(tc.seconds)
				if params["model"] != in.Model || params["mode"] != "t2v" || params["use_unlim"] != true || params["count"] != 1 || params["duration"] != duration || params["resolution"] != tc.resolution || params["aspect_ratio"] != tc.ratio || params["generate_audio"] != true || params["bitrate_mode"] != "standard" {
					t.Fatal("wrong upstream generation parameters", params)
				}
			}
			id, err := engine.Create(context.Background(), Account{}, req)
			if tc.allowed {
				if calls != 1 || id != "strict-job" || err != nil {
					t.Fatal("missing generation", id, calls, err)
				}
			} else {
				var refusal *UpstreamError
				if calls != 0 || id != "" || !errors.As(err, &refusal) || !refusal.BeforeGeneration {
					t.Fatal("request should have stopped before generation", id, calls, err)
				}
			}
		})
	}
}

func TestUnlimitedWorkerSendsOnlyExplicitOfficialOptIn(t *testing.T) {
	const official = `{"type":"object","required":["params"],"properties":{"params":{"anyOf":[{"anyOf":[{"type":"object","properties":{"use_unlim":{"type":"boolean"}}},{"type":"string"}]},{"type":"object","required":["ref"]}]}}}`
	for _, tc := range []struct {
		name, schema string
	}{
		{"official nested schema", official},
		{"opaque tool", `{"type":"object"}`},
		{"false only", `{"type":"object","properties":{"params":{"properties":{"use_unlim":{"type":"boolean","const":false}}}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, f := mcpFixture(t, "Ultra", "object")
			for i := range f.catalog {
				if f.catalog[i].Name == "generate_image" {
					f.catalog[i].InputSchema = json.RawMessage(tc.schema)
				}
			}
			f.catalog = append(f.catalog, mcpTool{Name: "models_explore", InputSchema: json.RawMessage(`{"type":"object"}`)})
			f.answers["models_explore"] = []string{`{"unlim":{"available":false}}`}
			calls := 0
			f.answers["generate_image"] = []string{`{"job_id":"strict-job"}`}
			f.onCall = func(name string, args map[string]any) {
				if name == "generate_image" {
					calls++
					params := args["params"].(map[string]any)
					if params["count"] != 1 || params["use_unlim"] != true || params["model"] != "gpt_image_2" {
						t.Fatal("unexpected payment mode", params)
					}
				}
			}
			req := imageWorkerInput{imageInput: imageInput{Model: "gpt-image-2", Prompt: "lake", UnlimitedOnly: true}}
			id, err := engine.CreateImage(context.Background(), Account{}, req)
			if calls != 1 || id != "strict-job" || err != nil {
				t.Fatal(id, err)
			}
		})
	}
}
