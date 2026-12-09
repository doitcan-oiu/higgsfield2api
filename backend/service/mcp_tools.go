package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The authenticated tool catalog is used for account management. Actual tool
// calls keep the desktop client's request shape without schema-based rewriting.
type higgsfieldTools interface {
	tools(context.Context) ([]mcpTool, error)
	call(context.Context, string, map[string]any, bool) (mcpResult, error)
}

type mcpEngine struct {
	allowance    mcpAllowanceCache
	auth         *mcpAuth
	rpc          higgsfieldTools
	uploadClient func(context.Context) (*http.Client, error)
}

func newMCPEngine(a Account) *mcpEngine {
	auth := newMCPAuth(a)
	rpc := newMCPRPC(auth.token)
	rpc.invalidate = auth.invalidate
	return &mcpEngine{auth: auth, rpc: rpc, uploadClient: mcpHTTPClient}
}

type toolObject map[string]json.RawMessage

func (o toolObject) text(fields ...string) string {
	for _, field := range fields {
		var s string
		if json.Unmarshal(o[field], &s) == nil && s != "" {
			return s
		}
	}
	return ""
}

func (o toolObject) object(field string) toolObject {
	var result toolObject
	_ = json.Unmarshal(o[field], &result)
	return result
}

func (o toolObject) records(field string) []toolObject {
	var result []toolObject
	_ = json.Unmarshal(o[field], &result)
	return result
}

func (o toolObject) number(fields ...string) *float64 {
	for _, key := range fields {
		var n *float64
		if json.Unmarshal(o[key], &n) == nil && n != nil {
			return n
		}
	}
	return nil
}

func (o toolObject) flag(key string) bool {
	return string(o[key]) == "true"
}

func toolFailure(status int, message string, uncertain bool) error {
	return &UpstreamError{Status: status, Message: message, Uncertain: uncertain}
}

func resultObject(r mcpResult) toolObject {
	var v toolObject
	if json.Unmarshal(r.StructuredContent, &v) == nil && len(v) > 0 {
		return v
	}
	for _, b := range r.Content {
		if b.Type != "text" {
			continue
		}
		var o toolObject
		if json.Unmarshal([]byte(b.Text), &o) == nil && o != nil {
			return o
		}
	}
	return nil
}

func invalidInputMessage(message string) bool {
	message = strings.ToLower(strings.TrimSpace(message))
	return message == "invalid_argument" || strings.HasPrefix(message, "input validation error:") || strings.HasPrefix(message, "mcp error -32602:")
}

// MCP can report input validation in structuredContent or a separate error
// block. Only inspect explicit error fields, never the echoed request params.
func invalidToolArguments(o toolObject, result mcpResult) bool {
	classify := func(fields toolObject) bool {
		detail := fields.object("error")
		for _, scope := range []toolObject{fields, detail} {
			if scope.text("error_code", "code") == "INVALID_ARGUMENT" || string(scope["code"]) == "-32602" {
				return true
			}
		}
		return invalidInputMessage(fields.text("error")) || invalidInputMessage(detail.text("message")) ||
			(result.IsError && invalidInputMessage(fields.text("message", "error_message")))
	}
	if classify(o) {
		return true
	}
	if !result.IsError && (o["error"] == nil || string(o["error"]) == "null") {
		return false
	}
	for _, block := range result.Content {
		if block.Type != "text" {
			continue
		}
		if result.IsError && invalidInputMessage(block.Text) {
			return true
		}
		var fields toolObject
		if json.Unmarshal([]byte(block.Text), &fields) == nil && classify(fields) {
			return true
		}
	}
	return false
}

// Never surface raw tool output; it can contain user info, prompts, signed URLs
// or billing links. A server request for an interactive recovery is not consent.
func toolRefusal(o toolObject, r mcpResult, submit bool) error {
	msg := strings.ToLower(o.text("error", "message", "error_message") + " " + o.object("error").text("message", "code"))
	for _, b := range r.Content {
		if o == nil && b.Type == "text" {
			msg += " " + strings.ToLower(b.Text)
		}
	}
	switch {
	case strings.Contains(msg, "insufficient credit"), strings.Contains(msg, "not enough credits"), strings.Contains(msg, "out of credits"), o.text("monetization_intent") == "topup", o.text("monetization_intent") == "auto_refill":
		return toolFailure(402, "Higgsfield MCP 工作区积分不足。", false)
	case o.text("recovery_tool") == "show_plans_and_credits", o.text("monetization_intent") == "upgrade", o.text("monetization_intent") == "trial", strings.Contains(msg, "not available in the app"), strings.Contains(msg, "not available in this client"), strings.Contains(msg, "not available in this app"), strings.Contains(msg, "not eligible"), strings.Contains(msg, "requires a subscription"):
		return toolFailure(403, "此工作区或 MCP 客户端没有该模型或试用权益。", false)
	case strings.Contains(msg, "rate limit"):
		return toolFailure(429, "Higgsfield MCP 请求受限。", false)
	case strings.Contains(msg, "session has expired"), strings.Contains(msg, "not authenticated"):
		return toolFailure(401, "Higgsfield MCP 授权已过期，请重新授权。", false)
	case strings.Contains(msg, "invalid input"), strings.Contains(msg, "invalid arguments"):
		return toolFailure(400, "Higgsfield MCP 拒绝了当前请求参数。", false)
	}
	return toolFailure(502, "Higgsfield MCP 未完成该工具调用。", submit)
}

// Match explicit rejection fields only. Prompts, recovery links, estimates,
// HTTP errors and generic subscription failures provide no billing evidence.
var unlimitedUnavailableInClient = regexp.MustCompile(`(?i)^unlimited (generations are|is) not available in (the|this) (app|client)( you are using)?(\.|$)`)

func unlimitedRefusal(o toolObject, r mcpResult) string {
	var message string
	classify := func(s string) {
		s = strings.TrimSpace(s)
		switch {
		case unlimitedUnavailableInClient.MatchString(s):
			message = "当前 MCP 客户端无法使用 Unlimited 生成，未扣积分。"
		case message == "" && strings.EqualFold(s, "use_unlim_not_available"):
			message = "Higgsfield MCP 已拒绝本次 Unlimited 生成，未扣积分。"
		}
	}
	detail := o.object("error")
	for _, fields := range []toolObject{o, detail, detail.object("data"), detail.object("details")} {
		for _, field := range []string{"error", "code", "type", "message", "error_message"} {
			classify(fields.text(field))
		}
	}
	if r.IsError {
		for _, b := range r.Content {
			if b.Type == "text" {
				classify(b.Text)
			}
		}
	}
	return message
}

// MCP can carry a receipt in structuredContent or a JSON text block beside
// a refusal. Accept only one consistent ID across the available receipts.
func receiptOnRefusal(o toolObject, r mcpResult) (toolObject, bool) {
	var receipt toolObject
	accept := func(candidate toolObject) bool {
		if !hasReceiptData(candidate) {
			return true
		}
		id := submittedID(candidate)
		if id == "" || (receipt != nil && submittedID(receipt) != id) {
			return false
		}
		receipt = candidate
		return true
	}
	if !accept(o) {
		return nil, false
	}
	for _, b := range r.Content {
		var candidate toolObject
		if b.Type == "text" && json.Unmarshal([]byte(b.Text), &candidate) == nil && !accept(candidate) {
			return nil, false
		}
	}
	return receipt, true
}

func (m *mcpEngine) invoke(ctx context.Context, name string, args map[string]any, submit bool) (toolObject, error) {
	return m.invokeChecked(ctx, name, args, submit, false)
}

func (m *mcpEngine) invokeChecked(ctx context.Context, name string, args map[string]any, submit, requireUnlimited bool) (toolObject, error) {
	params, _ := args["params"].(map[string]any)
	if requireUnlimited && params["use_unlim"] != true {
		return nil, &UpstreamError{Status: 403, Message: "仅限 Unlimited 的请求未携带明确的免费生成参数，已在提交前停止。", BeforeGeneration: true, UnlimitedRejected: true}
	}
	usesUnlimited := submit && (name == "generate_image" || name == "generate_video") && params["use_unlim"] == true
	result, err := m.rpc.call(ctx, name, args, submit)
	if err != nil {
		return nil, err
	}
	o := resultObject(result)
	var unlimitedMessage string
	if usesUnlimited {
		unlimitedMessage = unlimitedRefusal(o, result)
	}
	invalidArgument := invalidToolArguments(o, result)
	if invalidArgument || unlimitedMessage != "" || result.IsError || (o["error"] != nil && string(o["error"]) != "null") || o.text("recovery_tool") != "" || o.text("upgrade_url") != "" {
		// An explicit job receipt wins: a partially accepted operation must stay
		// pinned and be polled, even if the tool also reports a warning.
		if submit {
			receipt, clear := receiptOnRefusal(o, result)
			if !clear {
				return nil, toolFailure(502, "Higgsfield MCP 返回的任务凭据不明确。", true)
			}
			if receipt != nil {
				return receipt, nil
			}
			if unlimitedMessage != "" {
				return nil, &UpstreamError{Status: 403, Message: unlimitedMessage, UnlimitedRejected: true}
			}
		}
		if invalidArgument {
			message := "请求参数未通过校验。"
			if name == "generate_image" {
				reason := o.text("error", "message", "error_message")
				if reason == "" {
					reason = o.object("error").text("message")
				}
				if strings.HasPrefix(reason, "size ") && strings.Contains(reason, " exceeds the ") && strings.Contains(reason, " resolution tier") {
					message = "图片尺寸超过所选分辨率档位，请检查 size 和 resolution。"
				}
			}
			return nil, toolFailure(http.StatusBadRequest, message, false)
		}
		return nil, toolRefusal(o, result, submit)
	}
	if o == nil {
		if name == "media_confirm" {
			return toolObject{}, nil
		}
		return nil, toolFailure(502, "Higgsfield MCP 返回了无法识别的工具结果。", submit)
	}
	return o, nil
}

func hasReceiptData(o toolObject) bool {
	for _, key := range []string{"id", "job_id", "job_ids", "job", "jobs", "generation", "results"} {
		if v := strings.TrimSpace(string(o[key])); v != "" && v != "null" && v != "[]" {
			return true
		}
	}
	return false
}

// Count one is part of every submitted generation. A receipt can repeat its
// ID, but contradictory IDs cannot be safely assigned to one local job.
func submittedID(o toolObject) string {
	id := ""
	accept := func(candidate string) bool {
		if !upstreamJobID.MatchString(candidate) || (id != "" && candidate != id) {
			return false
		}
		id = candidate
		return true
	}
	if o["job_id"] != nil && !accept(o.text("job_id")) {
		return ""
	}
	if raw := o["job_ids"]; raw != nil {
		var ids []string
		if json.Unmarshal(raw, &ids) != nil || len(ids) != 1 || !accept(ids[0]) {
			return ""
		}
	}
	if raw := o["results"]; raw != nil {
		var rows []toolObject
		if json.Unmarshal(raw, &rows) != nil || len(rows) > 1 {
			return ""
		}
		for _, row := range rows {
			if !accept(row.text("id", "job_id")) {
				return ""
			}
			if row["job_id"] != nil && !accept(row.text("job_id")) {
				return ""
			}
		}
	}
	if other := o.text("id"); other != "" && other != id {
		return ""
	}
	return id
}

func (m *mcpEngine) generationBilling(ctx context.Context, model, expectedWorkspace, trialPlan string, reservedTrial, trialCompatible, unlimitedOnly bool) (bool, error) {
	info, err := m.inspect(ctx)
	if err != nil {
		return false, err
	}
	if info.Status != "ready" {
		return false, toolFailure(503, "请先完成 MCP 授权并选择计费工作区。", false)
	}
	if expectedWorkspace != "" && expectedWorkspace != info.WorkspaceID {
		return false, toolFailure(409, "账号当前计费工作区与任务分配时不同。", false)
	}
	if unlimitedOnly {
		// The provider is authoritative for model/parameter eligibility. The
		// submission path requires use_unlim=true and never retries as paid.
		return true, nil
	}
	// A local subscription note travels only with its free-only reservation.
	// The live workspace and plan must still match, and a current upstream
	// subscription status supersedes the note.
	boundTrial := reservedTrial && trialPlan != "" && expectedWorkspace != "" && strings.EqualFold(strings.TrimSpace(info.Plan), trialPlan)
	planChanged := trialPlan != "" && !boundTrial
	trial := info.hasFreeAllowance() || info.subscriptionTrial.trialOnly() || (boundTrial && info.Source == "")
	if !planChanged && trial && (trialCompatible || info.MCPUnlimModels != nil) && info.trialSupports(model) {
		return true, nil
	}
	if reservedTrial {
		return false, &UpstreamError{Status: 403, Message: "当前工作区、套餐或模型参数没有可用的 MCP 免费生成权益。", UnlimitedRejected: true}
	}
	if !info.canPay() {
		return false, toolFailure(403, "当前工作区或套餐没有可用于本次生成的权益。", false)
	}
	return false, nil
}

func (m *mcpEngine) Create(ctx context.Context, _ Account, r GenerateRequest) (string, error) {
	if err := validateNativeModel(r.Model); err != nil {
		return "", beforeGeneration(toolFailure(400, err.Error(), false))
	}
	if err := validateNativeParams(r.Params); err != nil {
		return "", beforeGeneration(toolFailure(400, err.Error(), false))
	}
	if err := validateVideoMedias(r.Medias); err != nil {
		return "", beforeGeneration(toolFailure(400, err.Error(), false))
	}
	params := make(map[string]any, len(r.Params)+8)
	for key, value := range r.Params {
		params[key] = value
	}
	if r.Seconds != "" {
		seconds, err := strconv.Atoi(r.Seconds)
		if err != nil || seconds < 1 || seconds > 3600 {
			return "", beforeGeneration(toolFailure(400, "Invalid video duration.", false))
		}
		if _, exists := params["duration"]; exists {
			return "", beforeGeneration(toolFailure(400, "seconds and duration cannot both be specified", false))
		}
		params["duration"] = seconds
	}
	if r.Size != "" {
		d, err := videoDimensions(r.Size)
		if err != nil {
			return "", beforeGeneration(toolFailure(400, err.Error(), false))
		}
		if _, exists := params["resolution"]; exists {
			return "", beforeGeneration(toolFailure(400, "size and resolution cannot both be specified", false))
		}
		if _, exists := params["aspect_ratio"]; exists {
			return "", beforeGeneration(toolFailure(400, "size and aspect_ratio cannot both be specified", false))
		}
		params["aspect_ratio"], params["resolution"] = d.ratio, d.resolution
	}
	hasMedia := r.ReferencePath != "" || len(r.Medias) > 0
	compatible := mcpTrialVideoRequest(r.Model, r.Size, r.Seconds, r.ReferencePath != "", r.Params, r.Medias, r.DraftJobID)
	trialOnly, err := m.generationBilling(ctx, r.Model, r.ExpectedWorkspace, r.TrialPlan, r.TrialOnly, compatible, r.UnlimitedOnly)
	if err != nil {
		return "", beforeGeneration(err)
	}
	params["model"], params["count"], params["use_unlim"] = r.Model, 1, trialOnly
	if r.Prompt != "" {
		params["prompt"] = r.Prompt
	}
	if r.DraftJobID != "" {
		if !upstreamJobID.MatchString(r.DraftJobID) {
			return "", beforeGeneration(toolFailure(400, "Invalid resolved draft job ID.", false))
		}
		params["draft_job_id"] = r.DraftJobID
	}
	if legacyVideoDefaults(r.Model, r.Params, r.Medias, r.DraftJobID) {
		if _, exists := params["mode"]; !exists {
			switch r.Model {
			case "seedance_2_0":
				params["mode"] = "std"
			case "seedance_2_5":
				params["mode"] = "t2v"
				if hasMedia {
					params["mode"] = "omni_reference"
				}
			}
		}
		if r.Model == "seedance_2_5" {
			if _, exists := params["generate_audio"]; !exists {
				params["generate_audio"] = true
			}
			if _, exists := params["bitrate_mode"]; !exists {
				params["bitrate_mode"] = "standard"
			}
		}
	}
	if r.Model == "seedance_2_5" && hasMedia && r.DraftJobID == "" {
		if _, explicit := params["mode"]; !explicit {
			params["mode"] = "omni_reference"
		}
	}
	if r.Model == "seedance_2_5" && params["draft"] == true && params["resolution"] == nil {
		params["resolution"] = "480p"
	}
	mode, _ := params["mode"].(string)
	if (r.Model == "seedance_2_5" && mode == "video_edit") || r.DraftJobID != "" {
		delete(params, "duration")
	}
	if (r.Model == "seedance_2_5" && (mode == "video_edit" || mode == "video_extension")) || r.DraftJobID != "" {
		delete(params, "aspect_ratio")
	}
	medias := make([]map[string]string, 0, len(r.Medias)+boolInt(r.ReferencePath != ""))
	if r.ReferencePath != "" {
		media, err := m.upload(ctx, r.ReferencePath)
		if err != nil {
			return "", beforeGeneration(err)
		}
		medias = append(medias, map[string]string{"role": "start_image", "value": media})
	}
	for _, ref := range r.Medias {
		media, err := m.uploadMedia(ctx, ref.Data)
		if err != nil {
			return "", beforeGeneration(err)
		}
		medias = append(medias, map[string]string{"role": ref.Role, "value": media})
	}
	if len(medias) > 0 {
		params["medias"] = medias
	}
	return m.submitGeneration(ctx, "generate_video", params, trialOnly)
}

func (m *mcpEngine) submitGeneration(ctx context.Context, tool string, params map[string]any, requireUnlimited bool) (string, error) {
	if params["use_unlim"] == true {
		// One accepted or ambiguous submission may consume the last free use.
		defer m.allowance.expirePositive()
	}
	answer, err := m.invokeChecked(ctx, tool, map[string]any{"params": params}, true, requireUnlimited)
	if err != nil {
		return "", err
	}
	if id := submittedID(answer); id != "" {
		return id, nil
	}
	// Never repeat a billable tool call without a unique receipt.
	if answer["unlim_choice"] != nil {
		return "", toolFailure(502, "Higgsfield MCP 返回了计费选择，未提供唯一的任务 ID。", true)
	}
	return "", toolFailure(502, "Higgsfield MCP 未返回唯一的任务 ID。", true)
}

func (m *mcpEngine) Get(ctx context.Context, _ Account, id string) (JobState, error) {
	if !upstreamJobID.MatchString(id) {
		return JobState{}, toolFailure(400, "无效的 MCP 任务 ID。", false)
	}
	o, err := m.invoke(ctx, "job_status", map[string]any{"jobId": id, "sync": true, "raw_data": true}, false)
	if err != nil {
		return JobState{}, err
	}
	g := o
	if raw := g.object("raw_data"); raw != nil {
		g = raw
	}
	if generation := g.object("generation"); generation != nil {
		g = generation
	}
	if actual := g.text("id", "job_id"); actual != "" && actual != id {
		return JobState{}, toolFailure(502, "MCP 返回了其他任务。", false)
	}
	var payment *float64
	if g.text("id", "job_id") == id {
		payment = validPayment(g.object("payment").number("credits"))
	}
	switch strings.ToLower(g.text("status")) {
	case "submitted", "queued", "pending", "in_queue", "created":
		return JobState{Status: "queued"}, nil
	case "processing", "in_progress", "running", "generating", "in-progress":
		progress := 0
		if n := g.number("progress"); n != nil {
			progress = max(0, min(99, int(*n)))
		}
		return JobState{Status: "in_progress", Progress: progress}, nil
	case "completed", "succeeded":
		result := g.object("results")
		if result == nil {
			if rows := g.records("results"); len(rows) == 1 {
				result = rows[0]
			}
		}
		// An explicit EXR result is the rendered ZIP; rawUrl may be its input.
		// For ordinary media, use the full result before a preview.
		for _, candidate := range []struct{ raw, mime string }{
			{result.text("exrUrl"), "application/zip"},
			{result.text("exr_url"), "application/zip"},
			{g.text("result_url"), ""},
			{result.text("rawUrl"), ""},
			{result.text("raw_url"), ""},
			{result.text("url"), ""},
			{g.text("min_result_url"), ""},
		} {
			u, err := url.Parse(candidate.raw)
			if err != nil || !validMediaURL(u) {
				continue
			}
			typ := candidate.mime
			if typ == "" {
				typ = videoResultMIME(result, u)
			}
			return JobState{Status: "completed", Progress: 100, ResultURL: candidate.raw, MIMEType: typ, CreditsUsed: payment, VideoOutput: readVideoOutput(result)}, nil
		}
		return JobState{}, toolFailure(502, "Higgsfield MCP 尚未提供有效的下载地址。", false)
	case "failed", "error", "canceled", "cancelled", "nsfw", "ip_detected", "moderated", "rejected":
		return JobState{Status: "failed", Error: "Higgsfield MCP 未完成该生成任务。", CreditsUsed: payment}, nil
	}
	return JobState{}, toolFailure(502, "Higgsfield MCP 返回了未知的任务状态。", false)
}

func (m *mcpEngine) Balance(ctx context.Context, _ Account) (json.RawMessage, error) {
	o, err := m.invoke(ctx, "balance", map[string]any{}, false)
	if err != nil {
		return nil, err
	}
	// Expose billing data only. Widget responses can include checkout details.
	v := map[string]any{"credits": o.number("credits", "available_credits"), "subscription_plan_type": reportedPlan(o)}
	return json.Marshal(v)
}

// Subscription names published by Higgsfield. Unknown plan descriptions
// have no authority to enable credit-funded submissions.
func isMCPPaidPlan(plan string) bool {
	switch strings.ToLower(strings.TrimSpace(plan)) {
	case "starter", "plus", "ultra", "team", "scale", "enterprise":
		return true
	}
	return false
}

func reportedPlan(o toolObject) string {
	if p := o.text("plan_type", "subscription_plan_type", "plan"); p != "" {
		return p
	}
	if p := o.object("plan").text("type", "name", "plan_type"); p != "" {
		return p
	}
	return o.object("subscription").text("plan_type", "plan", "name")
}

func trialDetails(o toolObject) (active bool, until int64) {
	p := strings.NewReplacer(" ", "_", "-", "_").Replace(strings.ToLower(reportedPlan(o)))
	active = p == "mcp_free_trial" || p == "mcp_trial" || p == "unlimited_mcp_trial"
	t := o.object("mcp_trial")
	if t == nil {
		t = o.object("subscription").object("mcp_trial")
	}
	if t != nil {
		status := strings.ToLower(t.text("status"))
		active = status == "active" || status == "trialing" || (status == "" && t.flag("active"))
		if t["active"] != nil && !t.flag("active") {
			active = false
		}
		if n := t.number("expires_at", "ends_at"); n != nil {
			until = int64(*n)
			if until > 1e12 {
				until /= 1000
			}
		} else if d, e := time.Parse(time.RFC3339, t.text("expires_at", "ends_at")); e == nil {
			until = d.Unix()
		} else if t["expires_at"] != nil || t["ends_at"] != nil {
			active = false
		}
	}
	return active && (until == 0 || until > time.Now().Unix()), until
}

func applyBalanceTrial(info *accountInfo, balance toolObject) error {
	if active, until := trialDetails(balance); active || until != 0 || balance.object("mcp_trial") != nil || balance.object("subscription").object("mcp_trial") != nil {
		info.MCPTrial, info.TrialExpiresAt = active, until
	}
	t := balance.object("free_trial")
	if t == nil {
		return nil
	}
	status := strings.ToLower(strings.TrimSpace(t.text("status")))
	ended := status == "expired" || status == "ended" || status == "canceled" || status == "cancelled"
	started := ended || status == "active" || status == "trialing" || t.text("kind") != "" || t.flag("unlim_available")

	// An omitted flag grants nothing. Still check both dates and the counter:
	// either can explicitly rule out an allowance reported by an older tool.
	raw := t["unlim_available"]
	reported := raw != nil && string(raw) != "null"
	if !reported {
		raw = json.RawMessage("true")
	}
	usable := !ended
	var expiresAt int64
	for _, field := range []string{"unlim_expires_at", "ends_at"} {
		grant, err := parseMCPAllowance(toolObject{"available": raw, "remaining": t["unlim_remaining"], "expires_at": t[field]})
		if err != nil {
			return err
		}
		usable = usable && *grant.available
		if grant.expiresAt > 0 && (expiresAt == 0 || grant.expiresAt < expiresAt) {
			expiresAt = grant.expiresAt
		}
	}
	if expiresAt > 0 {
		info.TrialExpiresAt = expiresAt
		started = true
	}
	// offered_kind and eligible describe an invitation that a paid account
	// can also receive. Only an actual trial protects the account's credits.
	info.MCPTrialOnly = info.MCPTrialOnly || info.MCPTrial || started
	if reported || !usable {
		info.MCPUnlimAvailable = &usable
		info.MCPTrial = usable
	}
	return nil
}

func (m *mcpEngine) memberships(ctx context.Context) ([]toolObject, error) {
	o, err := m.invoke(ctx, "list_workspaces", map[string]any{}, false)
	if err != nil {
		return nil, err
	}
	for _, key := range []string{"workspaces", "items", "results"} {
		if rows := o.records(key); rows != nil {
			return rows, nil
		}
	}
	return nil, toolFailure(502, "Higgsfield MCP 未返回工作区列表。", false)
}

func needsMCPLogin(err error) bool {
	var upstream *UpstreamError
	return errors.As(err, &upstream) && (upstream.Status == 401 || (upstream.Status == 503 && upstream.Message == loginRequiredMessage))
}

func (m *mcpEngine) inspect(ctx context.Context) (accountInfo, error) {
	out := accountInfo{Status: "login_required", Workspaces: []workspaceInfo{}}
	if !m.auth.configured() {
		return out, nil
	}
	out.Configured = true
	rows, err := m.memberships(ctx)
	out.Name, out.Email = m.auth.profile()
	var upstream *UpstreamError
	if needsMCPLogin(err) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	out.Status = "workspace_required"
	if len(rows) == 1 && !rows[0].flag("is_selected") {
		id := rows[0].text("id", "workspace_id")
		if !identifier.MatchString(id) {
			return out, toolFailure(502, "MCP 工作区 ID 无效。", false)
		}
		rows, err = m.selectMembership(ctx, id)
		if needsMCPLogin(err) {
			out.Status = "login_required"
			return out, nil
		}
		if err != nil {
			return out, err
		}
	}
	for _, w := range rows {
		id := w.text("id", "workspace_id")
		if !identifier.MatchString(id) {
			return out, toolFailure(502, "MCP 工作区 ID 无效。", false)
		}
		out.Workspaces = append(out.Workspaces, workspaceInfo{ID: id, Name: w.text("name", "workspace_name")})
		if w.flag("is_selected") {
			if out.WorkspaceID != "" {
				return out, toolFailure(502, "MCP 返回了多个当前计费工作区。", false)
			}
			out.WorkspaceID = id
			out.Plan = reportedPlan(w)
			out.subscriptionTrial = reportedSubscriptionTrial(w)
			out.Credits = w.number("credits", "available_credits")
			if email := w.text("email"); email != "" {
				out.Email = email
			}
			out.MCPTrial, out.TrialExpiresAt = trialDetails(w)
		}
	}
	if out.WorkspaceID == "" {
		return out, nil
	}
	b, err := m.invoke(ctx, "balance", map[string]any{}, false)
	if errors.As(err, &upstream) {
		if needsMCPLogin(err) {
			out.Status = "login_required"
			return out, nil
		}
		if upstream.Status == 402 {
			if probeErr := m.applyMCPAllowance(ctx, &out); probeErr != nil {
				return out, probeErr
			}
			if out.MCPTrial {
				out.Status = "ready"
				return out, nil
			}
		}
	}
	if err != nil {
		return out, err
	}
	if plan := reportedPlan(b); plan != "" {
		if out.Plan != "" && !strings.EqualFold(plan, out.Plan) {
			out.subscriptionTrial = subscriptionTrial{}
		}
		out.Plan = plan
	}
	if trial := reportedSubscriptionTrial(b); trial.Source != "" {
		out.subscriptionTrial = trial
	}
	if credits := b.number("credits", "available_credits"); credits != nil {
		out.Credits = credits
	}
	if email := b.text("email"); email != "" {
		out.Email = email
	}
	if err := applyBalanceTrial(&out, b); err != nil {
		return out, err
	}
	if err := m.applyMCPAllowance(ctx, &out); err != nil {
		return out, err
	}
	out.Status = "ready"
	return out, nil
}

func (m *mcpEngine) setWorkspace(ctx context.Context, id string) error {
	if !identifier.MatchString(id) {
		return toolFailure(400, "无效的 MCP 工作区。", false)
	}
	rows, err := m.memberships(ctx)
	if err != nil {
		return err
	}
	for _, w := range rows {
		if w.text("id", "workspace_id") == id {
			if w.flag("is_selected") {
				return nil
			}
			_, err = m.selectMembership(ctx, id)
			return err
		}
	}
	return toolFailure(http.StatusBadRequest, "该账号没有此 MCP 工作区。", false)
}

func (m *mcpEngine) selectMembership(ctx context.Context, id string) ([]toolObject, error) {
	if _, err := m.invoke(ctx, "select_workspace", map[string]any{"workspace_id": id}, false); err != nil {
		return nil, err
	}
	rows, err := m.memberships(ctx)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if row.text("id", "workspace_id") == id && row.flag("is_selected") {
			return rows, nil
		}
	}
	return nil, toolFailure(502, "MCP 未确认切换到指定工作区。", false)
}
