package service

import (
	"context"
	"maps"
)

func (m *mcpEngine) CreateImage(ctx context.Context, _ Account, r imageWorkerInput) (string, error) {
	if err := r.validate(); err != nil {
		return "", toolFailure(400, err.Error(), false)
	}
	trialOnly, err := m.generationBilling(ctx, r.Model, r.ExpectedWorkspace, r.TrialPlan, r.TrialOnly, mcpTrialImage(r.imageInput), r.UnlimitedOnly)
	if err != nil {
		return "", beforeGeneration(err)
	}
	params := maps.Clone(r.Params)
	if params == nil {
		params = make(map[string]any)
	}
	params["model"], params["count"], params["use_unlim"] = r.Model, 1, trialOnly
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
	if r.Quality != "auto" {
		params["quality"] = r.Quality
	}
	if r.Background != "auto" {
		params["background"] = r.Background
	}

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
