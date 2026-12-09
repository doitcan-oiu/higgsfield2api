package service

import (
	"context"
	"maps"
)

func (m *mcpEngine) CreateImage(ctx context.Context, _ Account, r imageWorkerInput) (string, error) {
	if err := r.validate(); err != nil {
		return "", beforeGeneration(toolFailure(400, err.Error(), false))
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
	if isGPTImage25Or26(r.Model) {
		dimensions, err := r.gptImageDimensions()
		if err != nil {
			return "", beforeGeneration(toolFailure(400, err.Error(), false))
		}
		delete(params, "size")
		maps.Copy(params, dimensions)
	} else if r.NativeSize || !legacy {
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
	if r.Model == "gpt_image_2_5" {
		// OpenAI clients may request auto. On 2.5 this means the model
		// default, while 2.6 has a distinct, supported native auto value.
		if params["quality"] == "auto" {
			delete(params, "quality")
		}
		// This model uses the common count=1 field instead of batch_size.
		delete(params, "batch_size")
	}
	trialOnly, err := m.generationBilling(ctx, r.Model, r.ExpectedWorkspace, r.TrialPlan, r.TrialOnly, mcpTrialImage(r.imageInput), r.UnlimitedOnly)
	if err != nil {
		return "", beforeGeneration(err)
	}
	params["use_unlim"] = trialOnly

	refs := r.referenceMedias()
	medias := make([]map[string]string, 0, len(refs))
	for _, ref := range refs {
		media, err := m.uploadMedia(ctx, ref.Data)
		if err != nil {
			return "", err
		}
		role := ref.Role
		if isGPTImage25Or26(r.Model) && role == "image_references" {
			// The model catalog calls this slot image_references. The
			// generate_image tool accepts the wire role image for it.
			role = "image"
		}
		medias = append(medias, map[string]string{"role": role, "value": media})
	}
	if len(medias) != 0 {
		params["medias"] = medias
	}
	return m.submitGeneration(ctx, "generate_image", params, trialOnly)
}
