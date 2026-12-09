package service

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

func isGPTImage26(model string) bool {
	return model == "gpt_image_2_6" || model == "gpt_image_2_6_flare"
}

func isGPTImage25Or26(model string) bool {
	return model == "gpt_image_2_5" || isGPTImage26(model)
}

func imageOptionEnum(params map[string]any, key string, nullable bool, choices ...string) error {
	value, present := params[key]
	if !present || (value == nil && nullable) {
		return nil
	}
	if text, ok := value.(string); ok && slices.Contains(choices, text) {
		return nil
	}
	return fmt.Errorf("%s 可选值为 %s。", key, strings.Join(choices, "、"))
}

// Validate the model controls on the original input without rewriting it.
// Presentation options have already been split out by the public API.
func (p imageInput) validateGPTImageOptions() error {
	if !isGPTImage25Or26(p.Model) {
		return nil
	}
	quality := []string{"auto", "low", "medium", "high", "xhigh", "max"}
	if err := imageOptionEnum(p.Params, "quality", false, quality...); err != nil {
		return err
	}
	if err := imageOptionEnum(p.Params, "background", true, "auto", "opaque", "transparent"); err != nil {
		return err
	}
	// Private worker calls can carry these two fields separately. They would
	// otherwise override the public model parameters when building the tool call.
	if !slices.Contains(quality, p.Quality) {
		return fmt.Errorf("quality 可选值为 %s。", strings.Join(quality, "、"))
	}
	if p.Background != "auto" && p.Background != "transparent" && p.Background != "opaque" {
		return errors.New("background 可选值为 auto、opaque、transparent。")
	}
	if p.Model == "gpt_image_2_5" {
		if err := imageOptionEnum(p.Params, "variant", false, "flare", "sunburst"); err != nil {
			return err
		}
		if _, present := p.Params["output_format"]; present {
			return errors.New("GPT Image 2.5 没有声明原生 output_format。需要交付 PNG 或 JPEG 时可使用顶层 output_format。")
		}
		for _, key := range []string{"frame_count", "frame_duration_ms"} {
			if _, present := p.Params[key]; present {
				return fmt.Errorf("GPT Image 2.5 不支持 GIF 动画参数 %s。", key)
			}
		}
		return nil
	}
	if _, present := p.Params["variant"]; present {
		return errors.New("GPT Image 2.6 使用模型名选择版本，请选 gpt_image_2_6 或 gpt_image_2_6_flare。")
	}
	if err := imageOptionEnum(p.Params, "output_format", false, "png", "jpeg", "webp", "gif", "svg"); err != nil {
		return err
	}
	for _, field := range []struct {
		name     string
		min, max int
	}{
		{"frame_count", 2, 64},
		{"frame_duration_ms", 20, 2000},
	} {
		value := p.Params[field.name]
		if value == nil {
			continue
		}
		if p.Params["output_format"] != "gif" {
			return fmt.Errorf("%s 仅适用于 params.output_format=gif。", field.name)
		}
		if !nativeWholeInRange(value, field.min, field.max) {
			return fmt.Errorf("%s 须为 %d 至 %d 的整数。", field.name, field.min, field.max)
		}
	}
	return nil
}
