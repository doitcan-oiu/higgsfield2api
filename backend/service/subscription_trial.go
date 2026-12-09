package service

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

type subscriptionTrial struct {
	Active    bool   `json:"subscription_trial,omitempty"`
	ExpiresAt int64  `json:"subscription_trial_expires_at,omitempty"`
	Source    string `json:"subscription_trial_source,omitempty"`
	Lifecycle string `json:"subscription_status,omitempty"`
}

func reportedSubscriptionTrial(o toolObject) subscriptionTrial {
	s := o.object("subscription")
	status := o.text("subscription_status")
	if status == "" {
		status = s.text("status")
	}
	var t subscriptionTrial
	// A pricing offer, the plan name, the balance and MCP model quotas do not
	// establish the lifecycle state of the workspace subscription.
	status = strings.ToLower(strings.TrimSpace(status))
	switch status {
	case "trialing", "in_trial":
		t.Active = true
		t.Lifecycle = status
	case "active", "canceled", "cancelled", "expired", "past_due", "unpaid", "paused", "incomplete", "incomplete_expired":
		t.Lifecycle = status
	default:
		var value string
		for _, raw := range []json.RawMessage{o["is_subscription_trial"], s["is_trial"]} {
			if string(raw) == "true" || string(raw) == "false" {
				value = string(raw)
				break
			}
		}
		if value == "" {
			return t
		}
		t.Active = value == "true"
	}
	t.Source = "upstream"
	if !t.Active {
		return t
	}
	for _, raw := range []json.RawMessage{o["subscription_trial_expires_at"], s["trial_end"], s["trial_ends_at"], s["trial_expires_at"]} {
		var n int64
		var stamp string
		if json.Unmarshal(raw, &n) == nil && n > 0 {
			if n >= 1e12 {
				n /= 1000
			}
			t.ExpiresAt = n
			break
		}
		if json.Unmarshal(raw, &stamp) == nil {
			if end, err := time.Parse(time.RFC3339, stamp); err == nil {
				t.ExpiresAt = end.Unix()
				break
			}
		}
	}
	return t.current()
}

func (t subscriptionTrial) current() subscriptionTrial {
	if t.ExpiresAt > 0 && t.ExpiresAt <= time.Now().Unix() {
		t.Active = false
	}
	return t
}

// Expiry of a trial does not establish that its subscription converted to paid.
func (t subscriptionTrial) trialOnly() bool {
	return t.Active || t.ExpiresAt > 0 || t.Lifecycle == "trialing" || t.Lifecycle == "in_trial"
}

type trialBinding struct{ account, workspace, plan string }
type trialNotes map[trialBinding]int64

func (notes trialNotes) display(id string, info accountInfo) subscriptionTrial {
	if info.Source == "upstream" {
		return info.subscriptionTrial.current()
	}
	if info.Status == "ready" {
		key := trialBinding{id, info.WorkspaceID, strings.ToLower(strings.TrimSpace(info.Plan))}
		if expiry, ok := notes[key]; ok {
			return subscriptionTrial{Active: true, ExpiresAt: expiry, Source: "manual"}.current()
		}
	}
	return subscriptionTrial{}
}

func (s *Store) trialNotes(ctx context.Context, id string) (trialNotes, error) {
	query := "SELECT account_id,workspace_id,plan,expires_at FROM subscription_trial_notes"
	var args []any
	if id != "" {
		query += " WHERE account_id=?"
		args = append(args, id)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	notes := make(trialNotes)
	for rows.Next() {
		var key trialBinding
		var until int64
		if err := rows.Scan(&key.account, &key.workspace, &key.plan, &until); err != nil {
			return nil, err
		}
		notes[key] = until
	}
	return notes, rows.Err()
}

type trialNoteChange struct {
	WorkspaceID string `json:"workspace_id"`
	Plan        string `json:"plan"`
	Active      *bool  `json:"active"`
	ExpiresAt   int64  `json:"expires_at"`
}

func (s *Store) saveTrialNote(ctx context.Context, id string, info accountInfo, change trialNoteChange) (subscriptionTrial, error) {
	var t subscriptionTrial
	plan := strings.ToLower(strings.TrimSpace(change.Plan))
	if change.Active == nil || !identifier.MatchString(change.WorkspaceID) || plan == "" || len(plan) > 160 || change.ExpiresAt < 0 || change.ExpiresAt > 253402300799 || (change.ExpiresAt != 0 && (!*change.Active || change.ExpiresAt <= time.Now().Unix())) {
		return t, &UpstreamError{Status: 400, Message: "试用标注格式无效，到期时间可留空或填写未来时间。"}
	}
	if info.Status != "ready" || info.WorkspaceID != change.WorkspaceID || !strings.EqualFold(strings.TrimSpace(info.Plan), plan) {
		return t, &UpstreamError{Status: 409, Message: "工作区或套餐已变化，请刷新账号详情。"}
	}
	if info.Source == "upstream" {
		return t, &UpstreamError{Status: 409, Message: "Higgsfield 已提供订阅状态，请刷新账号详情。"}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return t, err
	}
	defer tx.Rollback()
	// A fenced workspace change or deletion wins over an already-started edit.
	var stale bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM managed_accounts WHERE id=? AND state<>'active')
		OR EXISTS(SELECT 1 FROM account_changes WHERE account_id=? AND expires_at>?)
		OR EXISTS(SELECT 1 FROM account_readiness WHERE id=? AND (ready=0 OR billing_key<>?))`,
		id, id, time.Now().UnixMilli(), id, billingIdentity(info)).Scan(&stale)
	if err != nil {
		return t, err
	}
	if stale {
		return t, &UpstreamError{Status: 409, Message: "账号状态已变化，请刷新账号详情。"}
	}
	if *change.Active {
		_, err = tx.ExecContext(ctx, `INSERT INTO subscription_trial_notes(account_id,workspace_id,plan,expires_at) VALUES(?,?,?,?)
			ON CONFLICT(account_id,workspace_id,plan) DO UPDATE SET expires_at=excluded.expires_at`, id, change.WorkspaceID, plan, change.ExpiresAt)
		t = subscriptionTrial{Active: true, ExpiresAt: change.ExpiresAt, Source: "manual"}
	} else {
		_, err = tx.ExecContext(ctx, "DELETE FROM subscription_trial_notes WHERE account_id=? AND workspace_id=? AND plan=?", id, change.WorkspaceID, plan)
	}
	if err != nil {
		return t, err
	}
	return t, tx.Commit()
}

func (c *console) setSubscriptionTrial(w http.ResponseWriter, r *http.Request, id string) {
	var change trialNoteChange
	if err := decodeJSON(http.MaxBytesReader(w, r.Body, 4<<10), &change); err != nil {
		apiError(w, 400, "invalid_trial_note", "试用标注格式无效。")
		return
	}
	ctx := r.Context()
	info, err := c.g.refreshReadiness(ctx, id)
	if err == nil {
		info, err = c.g.updateTrialNote(ctx, id, info, change)
	}
	if err == nil {
		c.audit(ctx, "info", "account.trial_label_updated", "已更新订阅试用标注", id, "")
	}
	c.respond(w, info, err)
}

// Serialize note commits and readiness publication so a concurrent probe of
// the same workspace cannot put an older billing classification back in cache.
func (g *gateway) updateTrialNote(ctx context.Context, id string, info accountInfo, change trialNoteChange) (accountInfo, error) {
	r := g.registry
	if r != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		info = r.cache[id].info
	}
	note, err := g.store.saveTrialNote(ctx, id, info, change)
	if err != nil {
		return info, err
	}
	info.subscriptionTrial = note
	if r != nil {
		entry := r.cache[id]
		entry.info = info
		r.setReadiness(id, entry)
	}
	return info, nil
}
