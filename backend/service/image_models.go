package service

import (
	"errors"
	"strings"
	"unicode/utf8"
)

// Public model IDs map to the model names accepted by the hosted MCP tool.
var imageModels = map[string]string{
	"gpt-image-2":     "gpt_image_2",
	"gpt_image_2":     "gpt_image_2",
	"nano_banana_pro": "nano_banana_pro",
	"nano_banana_2":   "nano_banana_2",
}

var imageAspectRatios = map[string]string{
	"auto": "1:1", "1024x1024": "1:1",
	"1536x1024": "3:2", "1024x1536": "2:3",
}

type imageInput struct {
	Model         string `json:"model"`
	Prompt        string `json:"prompt"`
	Size          string `json:"size"`
	Quality       string `json:"quality"`
	Background    string `json:"background"`
	Reference     []byte `json:"reference,omitempty"`
	UnlimitedOnly bool   `json:"unlimited_only,omitempty"`
}

type imageWorkerInput struct {
	imageInput
	TrialOnly         bool   `json:"trial_only,omitempty"`
	TrialPlan         string `json:"trial_plan,omitempty"`
	ExpectedWorkspace string `json:"expected_workspace,omitempty"`
}

func (p *imageInput) validate() error {
	if p.Model == "" {
		p.Model = "gpt_image_2"
	}
	canonical, ok := imageModels[p.Model]
	if !ok {
		return errors.New("Unknown image model. See GET /v1/models.")
	}
	p.Model = canonical
	if strings.TrimSpace(p.Prompt) == "" || !utf8.ValidString(p.Prompt) || utf8.RuneCountInString(p.Prompt) > 32000 || strings.ContainsRune(p.Prompt, 0) {
		return errors.New("prompt must contain 1–32000 characters.")
	}
	if p.Size == "" {
		p.Size = "auto"
	}
	if _, ok := imageAspectRatios[p.Size]; !ok {
		return errors.New("size must be auto, 1024x1024, 1536x1024, or 1024x1536.")
	}
	if p.Background == "" {
		p.Background = "auto"
	}
	if p.Background != "auto" {
		return errors.New("Only background=auto is supported.")
	}
	if p.Quality == "" {
		p.Quality = "auto"
	}
	if p.Model == "gpt_image_2" {
		switch p.Quality {
		case "auto", "low", "medium", "high":
		default:
			return errors.New("quality must be auto, low, medium, or high for GPT Image 2.")
		}
	} else if p.Quality != "auto" {
		return errors.New("Nano Banana models accept quality=auto.")
	}
	if len(p.Reference) > maxImage || (len(p.Reference) != 0 && imageSuffix(p.Reference) == "") {
		return errors.New("The reference must be a PNG, JPEG, or WebP image up to 10 MiB.")
	}
	return nil
}

// These text-to-image combinations fall within the published 72-hour MCP
// offer. The worker still checks live entitlement before submitting.
func mcpTrialImage(p imageInput) bool {
	if len(p.Reference) != 0 {
		return false
	}
	switch p.Model {
	case "gpt_image_2":
		return p.Quality == "auto" || p.Quality == "medium" || p.Quality == "low"
	case "nano_banana_pro", "nano_banana_2":
		return p.Quality == "auto"
	}
	return false
}
