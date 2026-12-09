package service

import (
	"bytes"
	"image"
	"image/png"
	"testing"
)

func TestReferenceImageTokens(t *testing.T) {
	var img bytes.Buffer
	if err := png.Encode(&img, image.NewGray(image.Rect(0, 0, 2560, 1440))); err != nil {
		t.Fatal(err)
	}
	if got, err := referenceImageTokens(img.Bytes()); err != nil || got != 1280 {
		t.Fatalf("large reference: got %d, %v", got, err)
	}
	if _, err := referenceImageTokens([]byte("\x89PNG\r\n\x1a\n")); err == nil {
		t.Fatal("accepted a PNG without dimensions")
	}
}

func TestVideoUsageEstimatesByModelAndPreset(t *testing.T) {
	for _, tc := range []struct {
		model, size string
		want        int64
	}{
		{"seedance_2_0", "854x480", 50220},
		{"seedance_2_0", "480x854", 50220},
		{"seedance_2_5", "854x480", 48038},
		{"seedance_2_5", "480x854", 48038},
		{"seedance_2_5", "1280x720", 108000},
		{"seedance_2_0", "1080x1920", 243000},
		{"kling3_0_turbo", "1280x720", 108000},
		{"seedance_2_5", "unknown", 0},
	} {
		usage := videoUsage(Job{Model: tc.model, Seconds: "5", Size: tc.size})
		if (usage == nil) != (tc.want == 0) || usage["completion_tokens"] != tc.want {
			t.Errorf("usage for %s %s = %v, want %d tokens", tc.model, tc.size, usage, tc.want)
		}
		if _, ok := usage["total_tokens"]; ok {
			t.Fatal("historical task without a recorded prompt count has a total")
		}
	}
}
