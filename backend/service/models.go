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
	Params                                      map[string]any
	Medias                                      []VideoMedia
	DraftJobID                                  string
}

type JobState struct {
	Status      string       `json:"status"`
	ResultURL   string       `json:"result_url,omitempty"`
	MIMEType    string       `json:"mime_type,omitempty"`
	Error       string       `json:"error,omitempty"`
	Progress    int          `json:"progress"`
	CreditsUsed *float64     `json:"credits_used,omitempty"`
	VideoOutput *videoOutput `json:"video_output,omitempty"`
}

// input is the internal wire format. Only bytes can cross the worker boundary.
type input struct {
	Model         string         `json:"model"`
	Prompt        string         `json:"prompt"`
	Seconds       string         `json:"seconds"`
	Size          string         `json:"size"`
	Reference     []byte         `json:"reference,omitempty"`
	UnlimitedOnly bool           `json:"unlimited_only,omitempty"`
	Params        map[string]any `json:"params,omitempty"`
	Medias        []VideoMedia   `json:"medias,omitempty"`
	DraftJobID    string         `json:"draft_job_id,omitempty"`
}

// Billing intent is set by the gateway after reservation on the private worker route.
type workerInput struct {
	input
	TrialOnly         bool   `json:"trial_only,omitempty"`
	ExpectedWorkspace string `json:"expected_workspace,omitempty"`
	TrialPlan         string `json:"trial_plan,omitempty"`
	DraftUpstreamID   string `json:"draft_upstream_id,omitempty"`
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
	if err := validateNativeModel(p.Model); err != nil {
		return err
	}
	if err := validateNativeParams(p.Params); err != nil {
		return err
	}
	legacy := legacyVideoDefaults(p.Model, p.Params, p.Medias, p.DraftJobID)
	if !utf8.ValidString(p.Prompt) || utf8.RuneCountInString(p.Prompt) > 50000 || strings.ContainsRune(p.Prompt, 0) || (legacy && strings.TrimSpace(p.Prompt) == "") {
		return errors.New("prompt must be valid text up to 50000 characters; legacy video requests require a prompt")
	}
	if p.DraftJobID != "" && !upstreamJobID.MatchString(p.DraftJobID) {
		return errors.New("draft_job_id must be a gateway task ID")
	}
	if p.Seconds != "" {
		seconds, err := strconv.Atoi(p.Seconds)
		if err != nil || seconds < 1 || seconds > 3600 {
			return errors.New("seconds must be an integer between 1 and 3600")
		}
		if _, exists := p.Params["duration"]; exists {
			return errors.New("seconds and duration cannot both be specified")
		}
	} else if _, native := p.Params["duration"]; !native && legacy {
		p.Seconds = durations[p.Model][0]
	}
	if p.Size != "" {
		if _, err := videoDimensions(p.Size); err != nil {
			return err
		}
		if _, exists := p.Params["resolution"]; exists {
			return errors.New("size and resolution cannot both be specified")
		}
		if _, exists := p.Params["aspect_ratio"]; exists {
			return errors.New("size and aspect_ratio cannot both be specified")
		}
	} else if legacy && p.Params["resolution"] == nil && p.Params["aspect_ratio"] == nil {
		p.Size = "1280x720"
	}
	if len(p.Reference) > maxImage {
		return errors.New("Reference image exceeds 10 MiB.")
	}
	if len(p.Reference) > 0 && imageSuffix(p.Reference) == "" {
		return errors.New("input_reference must be a PNG, JPEG, or WebP file.")
	}
	if err := validateVideoMedias(p.Medias); err != nil {
		return err
	}
	total := len(p.Reference)
	for _, m := range p.Medias {
		total += len(m.Data)
	}
	if total > maxMediaTotal || len(p.Medias)+boolInt(len(p.Reference) > 0) > maxMediaCount {
		return errors.New("combined media references exceed 50 files or 64 MiB")
	}
	return nil
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func legacyVideoDefaults(model string, params map[string]any, medias []VideoMedia, draft string) bool {
	return len(durations[model]) > 0 && len(params) == 0 && len(medias) == 0 && draft == ""
}

func videoDimensions(size string) (dimensions, error) {
	if resolution, ratio := presetForSize(size); resolution != "" {
		return dimensions{ratio: ratio, resolution: resolution}, nil
	}
	parts := strings.Split(size, "x")
	if len(parts) != 2 {
		return dimensions{}, errors.New("size must be WIDTHxHEIGHT")
	}
	w, e1 := strconv.Atoi(parts[0])
	h, e2 := strconv.Atoi(parts[1])
	if e1 != nil || e2 != nil || w < 1 || h < 1 || w > 16384 || h > 16384 {
		return dimensions{}, errors.New("size dimensions must be between 1 and 16384")
	}
	a, b := w, h
	for b != 0 {
		a, b = b, a%b
	}
	return dimensions{ratio: fmt.Sprintf("%d:%d", w/a, h/a), resolution: strconv.Itoa(min(w, h)) + "p"}, nil
}
