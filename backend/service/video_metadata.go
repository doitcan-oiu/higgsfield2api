package service

import (
	"context"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// The status tool can supply measured output properties even when the request
// uses automatic duration or aspect ratio. Preserve each available property.
type videoOutput struct {
	Seconds float64 `json:"seconds,omitempty"`
	Width   int     `json:"width,omitempty"`
	Height  int     `json:"height,omitempty"`
	FPS     float64 `json:"fps,omitempty"`
}

func readVideoOutput(result toolObject) *videoOutput {
	number := func(keys ...string) float64 {
		if n := result.number(keys...); n != nil {
			return *n
		}
		return 0
	}
	v := videoOutput{Seconds: number("durationSec", "duration_sec"), FPS: number("fps", "frame_rate")}
	w, h := number("width"), number("height")
	if w == math.Trunc(w) && h == math.Trunc(h) && w > 0 && w <= 16384 && h > 0 && h <= 16384 {
		v.Width, v.Height = int(w), int(h)
	}
	if seconds, size, fps := v.values(); seconds == "" && size == "" && fps == 0 {
		return nil
	}
	return &v
}

func (v videoOutput) values() (seconds, size string, fps float64) {
	if v.Seconds > 0 && v.Seconds <= 86400 {
		seconds = strconv.FormatFloat(v.Seconds, 'f', -1, 64)
	}
	if v.Width > 0 && v.Width <= 16384 && v.Height > 0 && v.Height <= 16384 {
		size = strconv.Itoa(v.Width) + "x" + strconv.Itoa(v.Height)
	}
	if v.FPS > 0 && v.FPS <= 240 {
		fps = v.FPS
	}
	return
}

// Some models return just a URL for an adaptive render. Inspect a bounded
// prefix of that artifact when neither the receipt nor request fixed its size
// or duration. An unreadable container must not block a completed task.
func (g *gateway) fillVideoOutput(ctx context.Context, j Job, state *JobState) {
	if g.media == nil || j.Kind != "video" || state.Status != "completed" || j.Status == "completed" || state.MIMEType == "application/zip" {
		return
	}
	var v videoOutput
	if state.VideoOutput != nil {
		v = *state.VideoOutput
	}
	seconds, size, _ := v.values()
	requested, _ := strconv.ParseFloat(j.Seconds, 64)
	if (seconds != "" || requested > 0) && (size != "" || strings.Contains(j.Size, "x")) {
		return
	}
	const maxHeader = 1 << 20
	probe, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	resp, err := g.fetchAsset(probe, http.MethodGet, state.ResultURL, "bytes=0-1048575")
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return
	}
	buf, err := io.ReadAll(io.LimitReader(resp.Body, maxHeader))
	if err != nil {
		return
	}
	info, err := mediaMetadata(buf)
	if err != nil || info.Kind != "video" {
		return
	}
	if size == "" {
		v.Width, v.Height = info.Width, info.Height
	}
	if seconds == "" {
		v.Seconds = info.Duration
	}
	if seconds, size, fps := v.values(); seconds != "" || size != "" || fps != 0 {
		state.VideoOutput = &v
	}
}

// Output dimensions of the Seedance presets. Other models may specify exact
// pixels via size; unknown or adaptive output shapes don't produce token totals.
var seedanceSizes = map[string]map[string]string{
	"480p":  {"16:9": "854x480", "9:16": "480x854", "4:3": "752x560", "3:4": "560x752", "1:1": "640x640", "21:9": "992x432"},
	"720p":  {"16:9": "1280x720", "9:16": "720x1280", "4:3": "1112x834", "3:4": "834x1112", "1:1": "960x960", "21:9": "1470x630"},
	"1080p": {"16:9": "1920x1080", "9:16": "1080x1920", "4:3": "1664x1248", "3:4": "1248x1664", "1:1": "1440x1440", "21:9": "2206x946"},
	"4k":    {"16:9": "3840x2160", "9:16": "2160x3840", "4:3": "3326x2494", "3:4": "2494x3326", "1:1": "2880x2880", "21:9": "4398x1886"},
}

func outputPreset(model, resolution, ratio string) string {
	if strings.EqualFold(resolution, "480p") && strings.HasPrefix(model, "seedance_2_0") {
		if ratio == "16:9" {
			return "864x496"
		}
		if ratio == "9:16" {
			return "496x864"
		}
	}
	return seedanceSizes[strings.ToLower(resolution)][ratio]
}

func presetForSize(size string) (resolution, ratio string) {
	if d, ok := sizes[size]; ok {
		return d.resolution, d.ratio
	}
	for res, ratios := range seedanceSizes {
		for r, s := range ratios {
			if s == size {
				return res, r
			}
		}
	}
	return "", ""
}

func clipRatio(w, h int) string {
	if w <= 0 || h <= 0 {
		return ""
	}
	ratio := float64(w) / float64(h)
	for _, pair := range [][2]int{{16, 9}, {9, 16}, {4, 3}, {3, 4}, {1, 1}, {21, 9}} {
		if math.Abs(ratio/(float64(pair[0])/float64(pair[1]))-1) < 0.025 {
			return strconv.Itoa(pair[0]) + ":" + strconv.Itoa(pair[1])
		}
	}
	return ""
}

func describeVideo(p input, draft *Job) (Job, error) {
	j := Job{Kind: "video", Model: p.Model, Seconds: p.Seconds, Size: p.Size}
	j.IsDraft, _ = p.Params["draft"].(bool)
	text, err := videoPromptTokens(p.Prompt)
	if err != nil {
		return j, err
	}
	im, err := referenceImageTokens(p.Reference)
	if err != nil {
		return j, err
	}
	nativeText, err := nativePromptTokens(p.Params, "")
	if err != nil {
		return j, err
	}
	prompt := text + nativeText + im
	var firstVideoMS int64
	var haveClip bool
	var firstClipRatio string
	for _, m := range p.Medias {
		info, err := mediaMetadata(m.Data)
		if err != nil {
			return j, err
		}
		switch info.Kind {
		case "image":
			n, err := referenceImageTokens(m.Data)
			if err != nil {
				return j, err
			}
			prompt += n
		case "video":
			ms := int64(-1)
			if info.Duration > 0 && info.Duration <= 86400 {
				ms = int64(math.Round(info.Duration * 1000))
			}
			if !haveClip {
				firstVideoMS, haveClip = ms, true
				firstClipRatio = clipRatio(info.Width, info.Height)
			}
			if ms < 0 || j.InputVideoMS < 0 {
				j.InputVideoMS = -1
			} else {
				j.InputVideoMS += ms
			}
		}
	}
	j.PromptTokens = &prompt
	res, ratio := presetForSize(p.Size)
	// Seedance 2.5's MCP schema defaults to 5 seconds at 720p. Public
	// compatibility requests have already set their explicit legacy defaults.
	if p.Model == "seedance_2_5" && p.Size == "" {
		res = "720p"
	}
	if p.Model == "seedance_2_5" && j.Seconds == "" && p.Params["duration"] == nil {
		j.Seconds = "5"
	}
	if v, ok := p.Params["resolution"].(string); ok {
		res = v
	}
	if v, ok := p.Params["aspect_ratio"].(string); ok {
		ratio = v
	}
	if s, ok := nativeNumber(p.Params["duration"]); ok {
		j.Seconds = strconv.FormatFloat(s, 'f', -1, 64)
	}
	if fps, ok := nativeNumber(p.Params["fps"]); ok {
		j.VideoFPS = fps
	}
	if j.IsDraft && p.Model == "seedance_2_5" {
		res = "480p"
	}
	mode, _ := p.Params["mode"].(string)
	if p.Model == "seedance_2_5" && (mode == "video_edit" || mode == "video_extension") {
		ratio = firstClipRatio
		if ratio == "" {
			ratio = "auto"
		}
		if mode == "video_edit" {
			j.Seconds = ""
			if firstVideoMS > 0 {
				j.Seconds = strconv.FormatFloat(float64(firstVideoMS)/1000, 'f', -1, 64)
			}
		}
	}
	if draft != nil {
		j.Seconds, j.InputVideoMS, j.PromptTokens = draft.Seconds, draft.InputVideoMS, draft.PromptTokens
		_, ratio = presetForSize(draft.Size)
	}
	if ratio == "auto" || ratio == "adaptive" {
		j.Size = "auto"
	} else if res != "" && ratio != "" && (strings.HasPrefix(j.Model, "seedance_") || j.Model == "kling3_0_turbo") {
		j.Size = outputPreset(j.Model, res, ratio)
	} else if p.Params["resolution"] != nil || p.Params["aspect_ratio"] != nil {
		j.Size = ""
	}
	if width, ok := nativeNumber(p.Params["width"]); ok {
		if height, ok := nativeNumber(p.Params["height"]); ok && width == math.Trunc(width) && height == math.Trunc(height) && width > 0 && height > 0 && width <= 16384 && height <= 16384 {
			j.Size = strconv.Itoa(int(width)) + "x" + strconv.Itoa(int(height))
		}
	}
	return j, nil
}
