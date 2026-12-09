package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

type refusalRPC struct {
	*toolFixture
	reply mcpResult
	calls int
}

func (r *refusalRPC) call(_ context.Context, name string, _ map[string]any, submit bool) (mcpResult, error) {
	r.calls++
	if !submit || (name != "generate_image" && name != "generate_video") {
		r.t.Fatal("unexpected tool call", name)
	}
	return r.reply, nil
}

func TestExplicitUnlimitedRefusalsAndReceipts(t *testing.T) {
	const unavailable = "Unlimited generations are not available in the app you are using. They are available in: Claude chat, Claude Cowork, Claude Code, ChatGPT."
	const clientMessage = "当前 MCP 客户端无法使用 Unlimited 生成，未扣积分。"
	const genericMessage = "Higgsfield MCP 已拒绝本次 Unlimited 生成，未扣积分。"
	for _, tc := range []struct {
		name, tool, structured, text, wantMessage string
		unlimited, rejected, uncertain            bool
		id                                        string
	}{
		{name: "official plain error", tool: "generate_video", text: unavailable, unlimited: true, rejected: true, wantMessage: clientMessage},
		{name: "official structured error", tool: "generate_image", structured: `{"error":"Unlimited is not available in this client."}`, unlimited: true, rejected: true, wantMessage: clientMessage},
		{name: "typed nested rejection", tool: "generate_video", structured: `{"error":{"message":"failed","details":{"code":"use_unlim_not_available"}}}`, unlimited: true, rejected: true, wantMessage: genericMessage},
		{name: "generic code with specific reason", tool: "generate_video", structured: `{"code":"use_unlim_not_available"}`, text: unavailable, unlimited: true, rejected: true, wantMessage: clientMessage},
		{name: "generic code and echoed client text", tool: "generate_image", structured: `{"error":"use_unlim_not_available","params":{"prompt":"Unlimited is not available in this client."}}`, unlimited: true, rejected: true, wantMessage: genericMessage},
		{name: "paid request", tool: "generate_image", text: unavailable},
		{name: "generic subscription error", tool: "generate_video", structured: `{"error":"requires a subscription"}`, unlimited: true},
		{name: "generic failure", tool: "generate_image", structured: `{"error":"internal error"}`, unlimited: true, uncertain: true},
		{name: "echoed prompt", tool: "generate_image", structured: `{"error":"internal error","params":{"prompt":"use_unlim_not_available"}}`, unlimited: true, uncertain: true},
		{name: "receipt beside warning", tool: "generate_image", structured: `{"error":"use_unlim_not_available","job_id":"job-1"}`, unlimited: true, id: "job-1"},
		{name: "receipt in other block", tool: "generate_video", structured: `{"error":"use_unlim_not_available"}`, text: `{"results":[{"id":"job-2"}]}`, unlimited: true, id: "job-2"},
		{name: "conflicting receipts", tool: "generate_video", structured: `{"error":"use_unlim_not_available","job_id":"job-1"}`, text: `{"job_id":"job-2"}`, unlimited: true, uncertain: true},
		{name: "malformed receipt", tool: "generate_image", structured: `{"error":"use_unlim_not_available","job_id":"not valid"}`, unlimited: true, uncertain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, fixture := mcpFixture(t, "ultra", "object")
			r := &refusalRPC{toolFixture: fixture, reply: mcpResult{IsError: true, StructuredContent: json.RawMessage(tc.structured)}}
			if tc.text != "" {
				r.reply.Content = []mcpContent{{Type: "text", Text: tc.text}}
			}
			engine.rpc = r
			params := map[string]any{"model": "test"}
			if tc.unlimited {
				params["use_unlim"] = true
			}
			response, err := engine.invoke(context.Background(), tc.tool, map[string]any{"params": params}, true)
			if r.calls != 1 {
				t.Fatal("unexpected number of submissions", r.calls)
			}
			if tc.id != "" {
				if err != nil || submittedID(response) != tc.id {
					t.Fatal("lost accepted generation", response, err)
				}
				return
			}
			var failure *UpstreamError
			if !errors.As(err, &failure) || failure.BeforeGeneration || failure.UnlimitedRejected != tc.rejected || failure.Uncertain != tc.uncertain {
				t.Fatalf("wrong billing evidence: %+v", failure)
			}
			if tc.wantMessage != "" && (failure.Message != tc.wantMessage || failure.Status != 403) {
				t.Fatalf("incorrect rejection message or status: %+v", failure)
			}
		})
	}
}
