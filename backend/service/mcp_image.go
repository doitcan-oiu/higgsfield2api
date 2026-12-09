package service

import (
	"context"
	"errors"
	"maps"
	"strconv"
	"strings"
)

// GPT Image 2.6 defaults to the 1k tier even when an exact pixel size is
// supplied. Keep the exact dimensions and add the tier on the wire only.
func setGPTImage26Resolution(params map[string]any) error {
	size, _ := params["size"].(string)
	resolution, explicit := params["resolution"]
	tier, _ := resolution.(string)
	tier = strings.ToLower(tier)
	switch shorthand := strings.ToLower(size); shorthand {
	case "1k", "2k", "4k":
		if explicit && tier != shorthand {
			return errors.New("size and resolution specify different resolution tiers")
		}
		params["resolution"] = shorthand
		delete(params, "size")
		return nil
	}
	if explicit {
		switch tier {
		case "1k", "2k", "4k":
			params["resolution"] = tier
		}
		return nil
	}
	// GIF tiers use a per-frame pixel budget instead of a longest-side limit.
	if params["output_format"] == "gif" {
		return nil
	}
	width, height, ok := strings.Cut(size, "x")
	if !ok {
		return nil
	}
	w, widthErr := strconv.Atoi(width)
	h, heightErr := strconv.Atoi(height)
	if widthErr != nil || heightErr != nil || w <= 0 || h <= 0 {
		return nil
	}
	switch longest := max(w, h); {
	case longest > 1024 && longest <= 2048:
		params["resolution"] = "2k"
	case longest > 2048 && longest <= 4096:
		params["resolution"] = "4k"
	}
	return nil
}

func (m *mcpEngine) CreateImage(ctx context.Context, _ Account, r imageWorkerInput) (string, error) {
	if err := r.validate(); err != nil {
		return "", toolFailure(400, err.Error(), false)
	}
	params := maps.Clone(r.Params)
	if params == nil {
		params = make(map[string]any)
	}
	params["model"], params["count"] = r.Model, 1
	if r.Prompt != "" {
		params["prompt"] = r.Prompt
	}
	_, legacy := imageModels[r.Model]
	if r.NativeSize || !legacy {
		if r.NativeSize || r.Size != "auto" {
			params["size"] = r.Size
		}
	} else if ratio, compatible := imageAspectRatios[r.Size]; compatible {
		if _, native := params["aspect_ratio"]; !native && (r.Size != "auto" || legacy) {
			params["aspect_ratio"] = ratio
		}
	} else {
		params["size"] = r.Size
	}
	if r.Model == "gpt_image_2_6" {
		if err := setGPTImage26Resolution(params); err != nil {
			return "", beforeGeneration(toolFailure(400, err.Error(), false))
		}
	}
	if r.Quality != "auto" {
		params["quality"] = r.Quality
	}
	if r.Background != "auto" {
		params["background"] = r.Background
	}
	trialOnly, err := m.generationBilling(ctx, r.Model, r.ExpectedWorkspace, r.TrialPlan, r.TrialOnly, mcpTrialImage(r.imageInput), r.UnlimitedOnly)
	if err != nil {
		return "", beforeGeneration(err)
	}
	params["use_unlim"] = trialOnly

	medias := make([]map[string]string, 0, len(r.Medias)+1)
	if len(r.Reference) != 0 {
		media, err := m.uploadImage(ctx, r.Reference)
		if err != nil {
			return "", err
		}
		medias = append(medias, map[string]string{"role": "image", "value": media})
	}
	for _, ref := range r.Medias {
		media, err := m.uploadMedia(ctx, ref.Data)
		if err != nil {
			return "", err
		}
		medias = append(medias, map[string]string{"role": ref.Role, "value": media})
	}
	if len(medias) != 0 {
		params["medias"] = medias
	}
	return m.submitGeneration(ctx, "generate_image", params, trialOnly)
}
