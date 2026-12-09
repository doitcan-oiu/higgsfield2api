package service

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// Legacy aliases remain stable; other valid model IDs pass through to MCP.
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
	Model         string         `json:"model"`
	Prompt        string         `json:"prompt"`
	Size          string         `json:"size"`
	NativeSize    bool           `json:"native_size,omitempty"`
	Quality       string         `json:"quality"`
	Background    string         `json:"background"`
	Reference     []byte         `json:"reference,omitempty"`
	Medias        []VideoMedia   `json:"medias,omitempty"`
	Params        map[string]any `json:"params,omitempty"`
	UnlimitedOnly bool           `json:"unlimited_only,omitempty"`
}

type imageWorkerInput struct {
	imageInput
	TrialOnly         bool   `json:"trial_only,omitempty"`
	TrialPlan         string `json:"trial_plan,omitempty"`
	ExpectedWorkspace string `json:"expected_workspace,omitempty"`
}

// Keep the historical single-image representation in the request digest.
// Combine the old field and native media only for validation and upload.
func (p imageInput) referenceMedias() []VideoMedia {
	if len(p.Reference) == 0 {
		return p.Medias
	}
	return append([]VideoMedia{{Role: "image", Data: p.Reference}}, p.Medias...)
}

func (p *imageInput) validate() error {
	if p.Model == "" {
		p.Model = "gpt_image_2"
	}
	if p.Model == "image_2_6" {
		p.Model = "gpt_image_2_6"
	}
	canonical, legacy := imageModels[p.Model]
	if legacy {
		p.Model = canonical
	}
	if err := validateNativeModel(p.Model); err != nil {
		return err
	}
	if !utf8.ValidString(p.Prompt) || utf8.RuneCountInString(p.Prompt) > 32000 || strings.ContainsRune(p.Prompt, 0) || (legacy && strings.TrimSpace(p.Prompt) == "") {
		return errors.New("prompt must be valid text of at most 32000 characters and is required for the default image models.")
	}
	if p.Size == "" && !p.NativeSize {
		p.Size = "auto"
	}
	if !utf8.ValidString(p.Size) || len(p.Size) > 160 || strings.ContainsRune(p.Size, 0) {
		return errors.New("size must be a valid string up to 160 bytes.")
	}
	if p.Background == "" {
		p.Background = "auto"
	}
	if p.Quality == "" {
		p.Quality = "auto"
	}
	for key, value := range map[string]string{"quality": p.Quality, "background": p.Background} {
		if !utf8.ValidString(value) || len(value) > 160 || strings.ContainsRune(value, 0) {
			return fmt.Errorf("%s must be a valid string up to 160 bytes.", key)
		}
	}
	if len(p.Reference) > maxImage || (len(p.Reference) != 0 && imageSuffix(p.Reference) == "") {
		return errors.New("The reference must be a PNG, JPEG, or WebP image up to 10 MiB.")
	}
	refs := p.referenceMedias()
	if err := validateVideoMedias(refs); err != nil {
		return err
	}
	if len(refs) > 0 && isGPTImage25Or26(p.Model) {
		if len(refs) > 16 {
			return errors.New("This model accepts at most 16 reference images.")
		}
		format, _ := p.Params["output_format"].(string)
		if isGPTImage26(p.Model) && strings.EqualFold(strings.TrimSpace(format), "svg") {
			return errors.New("SVG output does not accept reference images.")
		}
		for _, ref := range refs {
			info, _ := mediaTypeOf(ref.Data) // Already checked by validateVideoMedias.
			if (ref.Role != "image" && ref.Role != "image_references") || info.Kind != "image" {
				return errors.New("Use an image file with role image_references or multipart field image for this model.")
			}
		}
	}
	if err := validateNativeParams(p.Params); err != nil {
		return err
	}
	if err := p.validateGPTImageOptions(); err != nil {
		return err
	}
	if isGPTImage25Or26(p.Model) {
		if _, err := p.gptImageDimensions(); err != nil {
			return err
		}
	}
	if legacy {
		if _, ok := p.Params["quality"]; ok {
			return errors.New("quality must use its dedicated request field")
		}
		if _, ok := p.Params["background"]; ok {
			return errors.New("background must use its dedicated request field")
		}
	}
	if _, explicit := p.Params["aspect_ratio"]; explicit && legacy && !p.NativeSize && p.Size != "auto" {
		return errors.New("size and aspect_ratio cannot both be specified.")
	}
	return nil
}

// OpenAI pixel sizes are delivery transforms. Native model sizes instead stay
// in the generation payload; the gateway preserves their returned dimensions.
func (p imageInput) responseSize() string {
	if _, legacy := imageModels[p.Model]; !legacy || p.NativeSize {
		return "auto"
	}
	if _, ok := imageAspectRatios[p.Size]; ok {
		return p.Size
	}
	return "auto"
}

func (p imageInput) requestedSize() string {
	if p.Size != "" && p.Size != "auto" {
		return p.Size
	}
	var spec []string
	for _, key := range []string{"resolution", "aspect_ratio"} {
		value, _ := p.Params[key].(string)
		if value != "" && value != "auto" && len(value) <= 160 {
			spec = append(spec, value)
		}
	}
	return strings.Join(spec, " · ")
}

// Preserve the legacy trial combinations. Native requests defer eligibility to
// the live entitlement and upstream unlimited-only generation decision.
func mcpTrialImage(p imageInput) bool {
	_, legacy := imageModels[p.Model]
	if !legacy || p.NativeSize || len(p.Medias) != 0 || len(p.Params) != 0 {
		return true
	}
	if len(p.Reference) != 0 || (p.Background != "" && p.Background != "auto") {
		return false
	}
	if _, ok := imageAspectRatios[p.Size]; !ok {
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
