package service

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

var gptAspectRatios = map[string][2]int{
	"1:1": {1, 1}, "3:2": {3, 2}, "2:3": {2, 3}, "4:3": {4, 3}, "3:4": {3, 4},
	"16:9": {16, 9}, "9:16": {9, 16}, "21:9": {21, 9}, "27:16": {27, 16}, "16:27": {16, 27},
	"9:8": {9, 8}, "8:9": {8, 9}, "4:5": {4, 5}, "5:4": {5, 4},
}

// Static images use the longest side. For GIF, MCP limits pixels per frame.
var gptResolutionTiers = [...]struct {
	name               string
	longest, gifPixels int
}{
	{"1k", 1024, 1075200},
	{"2k", 2048, 4194304},
	{"4k", 4096, 8294400},
}

// Return wire parameters without modifying the client request stored for
// idempotency. GPT Image 2.5 has presets only; both 2.6 models accept pixels.
func (p imageInput) gptImageDimensions() (map[string]any, error) {
	dims := make(map[string]any, 3)
	if raw, ok := p.Params["aspect_ratio"]; ok {
		ratio, _ := raw.(string)
		ratio = strings.ToLower(strings.TrimSpace(ratio))
		if _, supported := gptAspectRatios[ratio]; !supported && ratio != "auto" {
			return nil, errors.New("此模型的 aspect_ratio 须为 auto 或模型目录列出的比例。")
		}
		dims["aspect_ratio"] = ratio
	}
	var resolution string
	if raw, ok := p.Params["resolution"]; ok {
		resolution, _ = raw.(string)
		resolution = strings.ToLower(strings.TrimSpace(resolution))
		if resolution != "1k" && resolution != "2k" && resolution != "4k" {
			return nil, errors.New("此模型的 resolution 须为 1k、2k 或 4k。")
		}
		dims["resolution"] = resolution
	}
	if !p.NativeSize && (p.Size == "" || p.Size == "auto") {
		return dims, nil
	}
	size := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(p.Size)), "×", "x")
	switch size {
	case "auto":
		if isGPTImage26(p.Model) {
			dims["size"] = size
		}
		return dims, nil
	case "1k", "2k", "4k":
		if resolution != "" && resolution != size {
			return nil, errors.New("size 与 resolution 指定了不同的分辨率档位。")
		}
		dims["resolution"] = size
		return dims, nil
	}
	width, height, _ := strings.Cut(size, "x")
	w, errW := strconv.Atoi(width)
	h, errH := strconv.Atoi(height)
	if errW != nil || errH != nil || w <= 0 || h <= 0 {
		return nil, errors.New("size 须为 auto、1k、2k、4k 或正整数宽x高。")
	}
	format, _ := p.Params["output_format"].(string)
	gif := isGPTImage26(p.Model) && strings.EqualFold(format, "gif")
	if gif && (w%16 != 0 || h%16 != 0) {
		return nil, errors.New("GIF 每帧的宽和高须为 16 的倍数。")
	}
	if gif && max(w, h) > maxImageSide {
		return nil, fmt.Errorf("网关可交付的 GIF 每边最多 %d 像素。", maxImageSide)
	}
	var tier string
	for _, candidate := range gptResolutionTiers {
		if (gif && w <= candidate.gifPixels/h) || (!gif && max(w, h) <= candidate.longest) {
			tier = candidate.name
			break
		}
	}
	if tier == "" {
		if gif {
			return nil, errors.New("GIF 每帧不能超过 8294400 像素。")
		}
		return nil, errors.New("图片最长边不能超过 4096 像素。")
	}
	if p.Model == "gpt_image_2_5" {
		for label, ratio := range gptAspectRatios {
			if w*ratio[1] != h*ratio[0] {
				continue
			}
			if explicit := dims["aspect_ratio"]; explicit != nil && explicit != "auto" && explicit != label {
				return nil, errors.New("size 与 aspect_ratio 指定了不同的宽高比。")
			}
			if resolution != "" && resolution != tier {
				return nil, errors.New("size 与 resolution 指定了不同的分辨率档位。")
			}
			dims["aspect_ratio"], dims["resolution"] = label, tier
			return dims, nil
		}
		return nil, fmt.Errorf("GPT Image 2.5 不支持 %dx%d 的宽高比，请使用模型支持的 aspect_ratio 和 resolution。", w, h)
	}
	// On 2.6 an exact pixel size and a preset can both be supplied. Keep
	// both, including a caller's larger tier; only a smaller tier is invalid.
	if resolution != "" && resolution < tier {
		return nil, fmt.Errorf("图片尺寸超过 %s 档位，请使用 %s 或更高的 resolution。", resolution, tier)
	}
	dims["size"] = fmt.Sprintf("%dx%d", w, h)
	if resolution == "" && tier != "1k" {
		dims["resolution"] = tier
	}
	return dims, nil
}
