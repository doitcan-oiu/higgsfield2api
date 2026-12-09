package service

import (
	"bytes"
	"errors"
	"image"
	_ "image/gif"
	"math"
	"strconv"
	"strings"
)

// Use the Doubao Seed 2.0 image-understanding estimate for local accounting.
// Decode only the header, regardless of the uploaded raster's dimensions.
func referenceImageTokens(reference []byte) (int64, error) {
	if len(reference) == 0 {
		return 0, nil
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(reference))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return 0, errors.New("cannot read input_reference image dimensions")
	}
	pixels := int64(cfg.Width) * int64(cfg.Height)
	return min((pixels+1763)/1764, 1280), nil
}

// Missing adaptive dimensions or clip duration must not produce a fabricated total.
func videoUsage(j Job) map[string]int64 {
	usage := map[string]int64{}
	if j.PromptTokens != nil {
		usage["prompt_tokens"] = *j.PromptTokens
	}
	w, h, ok := strings.Cut(j.Size, "x")
	width, ew := strconv.ParseInt(w, 10, 32)
	height, eh := strconv.ParseInt(h, 10, 32)
	seconds, es := strconv.ParseFloat(j.Seconds, 64)
	fps := j.VideoFPS
	if fps == 0 {
		fps = 24
	}
	if ok && ew == nil && eh == nil && es == nil && width > 0 && width <= 16384 && height > 0 && height <= 16384 && seconds > 0 && seconds <= 86400 && j.InputVideoMS >= 0 && fps > 0 && fps <= 240 {
		// Before input accounting, the stored size was the request alias.
		// New jobs store output geometry and may receive exact pixels at completion.
		if j.PromptTokens == nil && j.Model == "seedance_2_0" && (j.Size == "854x480" || j.Size == "480x854") {
			width, height = 864, 496
		}
		output := int64(math.Round((seconds + float64(j.InputVideoMS)/1000) * float64(width*height) * fps / 1024))
		usage["completion_tokens"] = output
		if j.PromptTokens != nil {
			usage["total_tokens"] = *j.PromptTokens + output
		}
	}
	if len(usage) == 0 {
		return nil
	}
	return usage
}
