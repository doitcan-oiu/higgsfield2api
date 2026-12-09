package service

import "context"

func (m *mcpEngine) CreateImage(ctx context.Context, _ Account, r imageWorkerInput) (string, error) {
	if err := r.validate(); err != nil {
		return "", toolFailure(400, err.Error(), false)
	}
	trialOnly, err := m.generationBilling(ctx, r.Model, r.ExpectedWorkspace, r.TrialPlan, r.TrialOnly, mcpTrialImage(r.imageInput), r.UnlimitedOnly)
	if err != nil {
		return "", beforeGeneration(err)
	}
	params := map[string]any{
		"model": r.Model, "prompt": r.Prompt,
		"aspect_ratio": imageAspectRatios[r.Size], "count": 1, "use_unlim": trialOnly,
	}
	if r.Model == "gpt_image_2" && r.Quality != "auto" {
		params["quality"] = r.Quality
	}

	if len(r.Reference) != 0 {
		media, err := m.uploadImage(ctx, r.Reference)
		if err != nil {
			return "", err
		}
		params["medias"] = []map[string]string{{"role": "image", "value": media}}
	}
	return m.submitGeneration(ctx, "generate_image", params, trialOnly)
}
