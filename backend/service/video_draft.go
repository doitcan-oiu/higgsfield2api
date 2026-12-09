package service

import (
	"context"
	"database/sql"
	"errors"
	"slices"
)

// Clients refer to their own public draft ID. Resolve the private receipt only
// after authenticating the project, and never retry it on a different account.
func (g *gateway) resolveDraft(ctx context.Context, p project, in input, tiers *accountTiers) (*Job, error) {
	draft, err := g.store.Get(ctx, p.ID, in.DraftJobID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, toolFailure(404, "草稿任务不存在。", false)
	}
	if err != nil {
		return nil, err
	}
	if !draft.IsDraft || draft.Kind != "video" || draft.Model != in.Model || draft.Status != "completed" || !upstreamJobID.MatchString(draft.UpstreamID) || draft.WorkspaceID == "" {
		return nil, toolFailure(409, "请选择当前模型已完成且有工作区记录的草稿。", false)
	}
	otherAccount := func(id string) bool { return id != draft.AccountID }
	tiers.trial = slices.DeleteFunc(slices.Clone(tiers.trial), otherAccount)
	tiers.regular = slices.DeleteFunc(slices.Clone(tiers.regular), otherAccount)
	if current := tiers.workspace[draft.AccountID]; current != "" && current != draft.WorkspaceID {
		tiers.trial, tiers.regular = nil, nil
	}
	if tiers.workspace == nil {
		tiers.workspace = map[string]string{}
	}
	tiers.workspace[draft.AccountID] = draft.WorkspaceID
	return &draft, nil
}

// Legacy pinned workers have no gateway readiness cache. Discover the billing
// workspace before submitting their draft and fence the submission to it too.
func (g *gateway) bindDraftWorkspace(ctx context.Context, j Job, tiers accountTiers) error {
	if !j.IsDraft || tiers.workspace[j.AccountID] != "" {
		return nil
	}
	info, err := g.refreshReadiness(ctx, j.AccountID)
	if err != nil || info.Status != "ready" || !identifier.MatchString(info.WorkspaceID) {
		return &UpstreamError{Status: 409, Message: "无法确认草稿使用的工作区。", BeforeGeneration: true}
	}
	if _, err := g.store.db.ExecContext(ctx, "UPDATE jobs SET job_workspace_id=? WHERE id=? AND account_id=? AND upstream_id=''", info.WorkspaceID, j.ID, j.AccountID); err != nil {
		return err
	}
	tiers.workspace[j.AccountID] = info.WorkspaceID
	return nil
}
