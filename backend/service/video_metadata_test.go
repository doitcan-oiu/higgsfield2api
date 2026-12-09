package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestAutomaticVideoUsageCanReadArtifactHeader(t *testing.T) {
	clip := nativeTestMP4("isom", 7)
	g := gateway{media: &http.Client{Transport: mediaTransport(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Range") != "bytes=0-1048575" || r.Header.Get("Authorization") != "" {
			t.Fatalf("unexpected metadata request: %v", r.Header)
		}
		return &http.Response{StatusCode: 206, Body: io.NopCloser(bytes.NewReader(clip))}, nil
	})}}
	state := JobState{Status: "completed", ResultURL: "https://media.example/asset.mp4", VideoOutput: &videoOutput{Seconds: 7.25}}
	g.fillVideoOutput(t.Context(), Job{Kind: "video", Size: "auto"}, &state)
	seconds, size, _ := state.VideoOutput.values()
	if seconds != "7.25" || size != "1280x720" {
		t.Fatal("missing geometry or overwritten receipt", state.VideoOutput)
	}
}

func TestMultimodalVideoUsage(t *testing.T) {
	p := input{Model: "seedance_2_5", Prompt: "hello", Params: map[string]any{
		"mode": "omni_reference", "duration": 5, "resolution": "720p", "aspect_ratio": "16:9",
	}, Medias: []VideoMedia{
		{Role: "video_references", Data: nativeTestMP4("isom", 2)},
		{Role: "audio_references", Data: nativeTestMP4("M4A ", 9)},
		{Role: "video_references", Data: nativeTestMP4("isom", 3)},
	}}
	job, err := describeVideo(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	usage := videoUsage(job)
	if job.InputVideoMS != 5000 || usage["prompt_tokens"] != 1 || usage["completion_tokens"] != 216000 || usage["total_tokens"] != 216001 {
		t.Fatalf("unexpected multimodal estimate: %+v, %v", job, usage)
	}
	p.Params["mode"] = "video_edit"
	job, err = describeVideo(p, nil)
	if err != nil || job.Seconds != "2" || job.Size != "1280x720" {
		t.Fatalf("edit did not follow source clip: %+v, %v", job, err)
	}
	p.Medias[0].Data = nativeTestMP4("isom", 0)
	job, err = describeVideo(p, nil)
	if err != nil || job.InputVideoMS != -1 || len(videoUsage(job)) != 1 {
		t.Fatalf("unknown duration produced total: %+v, %v", job, err)
	}
}

func TestDraftCanOnlyBeFinalizedInItsOriginalProjectAndWorkspace(t *testing.T) {
	s := newVideoSystem(t)
	setStrictBillingPool(s, true)
	ctx := context.Background()
	initial := s.postJSON("owner-key", "draft", `{"model":"seedance_2_5","prompt":"hello","params":{"draft":true,"duration":6,"aspect_ratio":"16:9"}}`, 200)
	path := initial.header.Get("Location")
	id := strings.TrimPrefix(path, "/v1/videos/")
	parent, err := s.g.store.Get(ctx, "owner", id)
	if err != nil || !parent.IsDraft || parent.WorkspaceID == "" || parent.UpstreamID == "" {
		t.Fatal(parent, err)
	}
	body := `{"model":"seedance_2_5","params":{"draft_job_id":"` + id + `","duration":30,"resolution":"1080p"}}`
	s.postJSON("other-key", "cross-owner", body, 404)
	s.postJSON("owner-key", "premature", body, 409)
	err = s.g.store.Update(ctx, "owner", id, JobState{Status: "completed", ResultURL: "https://media.example/sample.mp4", VideoOutput: &videoOutput{Seconds: 6.25, Width: 854, Height: 480, FPS: 24}})
	if err != nil {
		t.Fatal(err)
	}
	completed := s.request(http.MethodGet, path, "owner-key", nil, nil, 200)
	if !bytes.Contains(completed.body, []byte(`"draft_id":"`+id+`"`)) || bytes.Contains(completed.body, []byte(parent.UpstreamID)) {
		t.Fatalf("unexpected public draft: %s", completed.body)
	}
	s.postJSON("owner-key", "wrong-model", strings.Replace(body, "seedance_2_5", "future-video", 1), 409)
	reg := s.g.registry
	reg.mu.Lock()
	cache := reg.cache[parent.AccountID]
	current := cache
	current.info.WorkspaceID = "other-workspace"
	reg.cache[parent.AccountID] = current
	reg.mu.Unlock()
	s.postJSON("owner-key", "workspace-changed", body, 503)
	reg.mu.Lock()
	reg.cache[parent.AccountID] = cache
	reg.mu.Unlock()
	child := s.postJSON("owner-key", "final", body, 200)
	if s.postJSON("owner-key", "final", body, 200).header.Get("Location") != child.header.Get("Location") {
		t.Fatal("finalization replay created another job")
	}
	job, err := s.g.store.Get(ctx, "owner", strings.TrimPrefix(child.header.Get("Location"), "/v1/videos/"))
	if err != nil || job.AccountID != parent.AccountID || job.WorkspaceID != parent.WorkspaceID || job.Seconds != "6.25" || job.Size != "1920x1080" || job.PromptTokens == nil || *job.PromptTokens != 1 {
		t.Fatal(job, err)
	}
	engine := s.engines[parent.AccountID]
	engine.mu.Lock()
	defer engine.mu.Unlock()
	if len(engine.requests) != 2 || engine.requests[1].DraftJobID != parent.UpstreamID || engine.requests[1].ExpectedWorkspace != parent.WorkspaceID {
		t.Fatalf("lost draft account affinity: %+v", engine.requests)
	}
}

func TestMeasuredOutputReplacesAutomaticSettings(t *testing.T) {
	e, f := mcpFixture(t, "Plus", "object")
	f.answers["job_status"] = []string{`{"generation":{"id":"up-1","status":"completed","results":{"rawUrl":"https://media.example/a.mp4","width":640,"height":360,"durationSec":5.5,"fps":30}}}`}
	state, err := e.Get(context.Background(), Account{}, "up-1")
	if err != nil || state.VideoOutput == nil {
		t.Fatal(state, err)
	}
	s := newVideoSystem(t)
	created := s.postJSON("owner-key", "auto", `{"model":"future-video","prompt":"hello","aspect_ratio":"auto"}`, 200)
	path := created.header.Get("Location")
	if err := s.g.store.Update(context.Background(), "owner", strings.TrimPrefix(path, "/v1/videos/"), state); err != nil {
		t.Fatal(err)
	}
	res := s.request(http.MethodGet, path, "owner-key", nil, nil, 200)
	var public struct {
		Size, Seconds string
		Usage         map[string]int64
	}
	if err := json.Unmarshal(res.body, &public); err != nil || public.Size != "640x360" || public.Seconds != "5.5" || public.Usage["completion_tokens"] != 37125 || public.Usage["total_tokens"] != 37126 {
		t.Fatalf("actual output ignored: %s, %v", res.body, err)
	}
}
