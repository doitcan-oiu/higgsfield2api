package service

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

type Account struct{ ID, Home string }

type GenerateRequest struct {
	Model, Prompt, Seconds, Size, ReferencePath string
	TrialOnly, UnlimitedOnly                    bool
	ExpectedWorkspace, TrialPlan                string
}

type JobState struct {
	Status      string   `json:"status"`
	ResultURL   string   `json:"result_url,omitempty"`
	Error       string   `json:"error,omitempty"`
	Progress    int      `json:"progress"`
	CreditsUsed *float64 `json:"credits_used,omitempty"`
}

// input is the internal wire format. Only bytes can cross the worker boundary.
type input struct {
	Model         string `json:"model"`
	Prompt        string `json:"prompt"`
	Seconds       string `json:"seconds"`
	Size          string `json:"size"`
	Reference     []byte `json:"reference,omitempty"`
	UnlimitedOnly bool   `json:"unlimited_only,omitempty"`
}

// Billing intent is set by the gateway after reservation on the private worker route.
type workerInput struct {
	input
	TrialOnly         bool   `json:"trial_only,omitempty"`
	ExpectedWorkspace string `json:"expected_workspace,omitempty"`
	TrialPlan         string `json:"trial_plan,omitempty"`
}

func durationRange(first, last int) []string {
	seconds := make([]string, 0, last-first+1)
	for n := first; n <= last; n++ {
		seconds = append(seconds, strconv.Itoa(n))
	}
	return seconds
}

const retiredVideoModel = "seedance1_5"

var durations = map[string][]string{
	"seedance_2_0":   durationRange(4, 15),
	"seedance_2_5":   durationRange(4, 30),
	"kling3_0_turbo": {"5", "10"},
}

type dimensions struct{ ratio, resolution string }

var sizes = map[string]dimensions{
	"854x480": {"16:9", "480p"}, "480x854": {"9:16", "480p"},
	"1280x720": {"16:9", "720p"}, "720x1280": {"9:16", "720p"},
	"1920x1080": {"16:9", "1080p"}, "1080x1920": {"9:16", "1080p"},
}

func mcpTrialVideo(model, size, seconds string, hasReference bool) bool {
	if hasReference || !slices.Contains(durations[model], seconds) {
		return false
	}
	res := sizes[size].resolution
	switch model {
	case "seedance_2_0":
		return res == "720p"
	case "seedance_2_5":
		return res == "480p" || res == "720p"
	}
	return false
}

func (p *input) validate() error {
	if p.Model == "" {
		p.Model = "seedance_2_5"
	}
	if p.Model == retiredVideoModel {
		return errors.New("Higgsfield 已停用 seedance1_5。请明确选择替代模型 seedance_2_5 或通过 GET /v1/models 查看可用模型。")
	}
	allowed, ok := durations[p.Model]
	if !ok {
		return errors.New("Unknown video model. See GET /v1/models.")
	}
	if strings.TrimSpace(p.Prompt) == "" || !utf8.ValidString(p.Prompt) || utf8.RuneCountInString(p.Prompt) > 5000 || strings.ContainsRune(p.Prompt, 0) {
		return errors.New("prompt must contain 1–5000 characters.")
	}
	if p.Seconds == "" {
		p.Seconds = allowed[0]
	}
	if !slices.Contains(allowed, p.Seconds) {
		return fmt.Errorf("Allowed seconds for %s are %s.", p.Model, strings.Join(allowed, ", "))
	}
	if p.Size == "" {
		p.Size = "1280x720"
	}
	d, ok := sizes[p.Size]
	if !ok {
		return errors.New("size must be 854x480, 480x854, 1280x720, 720x1280, 1920x1080, or 1080x1920.")
	}
	if d.resolution == "480p" && p.Model != "seedance_2_0" && p.Model != "seedance_2_5" {
		return fmt.Errorf("480p is unavailable for %s.", p.Model)
	}
	if len(p.Reference) > maxImage {
		return errors.New("Reference image exceeds 10 MiB.")
	}
	if len(p.Reference) > 0 && imageSuffix(p.Reference) == "" {
		return errors.New("input_reference must be a PNG, JPEG, or WebP file.")
	}
	return nil
}
