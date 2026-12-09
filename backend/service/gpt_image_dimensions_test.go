package service

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestGPTImageDimensionTiers(t *testing.T) {
	for _, tc := range []struct {
		model, size, format, resolution string
		wantSize, wantTier, wantRatio   any
	}{
		{"gpt_image_2_6_flare", "2048×1152", "png", "", "2048x1152", "2k", nil},
		{"gpt_image_2_6_flare", "2k", "", "", nil, "2k", nil},
		{"gpt_image_2_6", "1025x1025", "png", "", "1025x1025", "2k", nil},
		{"gpt_image_2_6", "2048x1152", "svg", "4K", "2048x1152", "4k", nil},
		{"gpt_image_2_6", "1600x128", "gif", "", "1600x128", nil, nil},
		{"gpt_image_2_6", "8192x16", "gif", "", "8192x16", nil, nil},
		{"gpt_image_2_6_flare", "1920x560", "gif", "", "1920x560", nil, nil},
		{"gpt_image_2_6_flare", "2048x2048", "gif", "", "2048x2048", "2k", nil},
		{"gpt_image_2_6_flare", "3840x2160", "gif", "", "3840x2160", "4k", nil},
		{"gpt_image_2_5", "1440x2560", "", "", nil, "4k", "9:16"},
	} {
		t.Run(tc.model+"_"+tc.format+"_"+tc.size, func(t *testing.T) {
			in := imageInput{Model: tc.model, Size: tc.size, NativeSize: true, Params: map[string]any{}}
			if tc.format != "" {
				in.Params["output_format"] = tc.format
			}
			if tc.resolution != "" {
				in.Params["resolution"] = tc.resolution
			}
			got, err := in.gptImageDimensions()
			if err != nil || got["size"] != tc.wantSize || got["resolution"] != tc.wantTier || got["aspect_ratio"] != tc.wantRatio {
				t.Fatalf("dimensions=%v err=%v", got, err)
			}
		})
	}
}

func TestGPTImageRejectsInvalidDimensions(t *testing.T) {
	for _, tc := range []struct {
		model, size string
		params      map[string]any
	}{
		{"gpt_image_2_6", "4097x16", nil},
		{"gpt_image_2_6", "0x0", nil},
		{"gpt_image_2_6", "2048x1152", map[string]any{"resolution": "1k"}},
		{"gpt_image_2_6_flare", "513x512", map[string]any{"output_format": "gif"}},
		{"gpt_image_2_6", "16384x16", map[string]any{"output_format": "gif"}},
		{"gpt_image_2_6_flare", "3856x2160", map[string]any{"output_format": "gif"}},
		{"gpt_image_2_6_flare", "3008x2048", map[string]any{"output_format": "gif", "resolution": "2k"}},
		{"gpt_image_2_5", "1920x1080", map[string]any{"aspect_ratio": "1:1"}},
		{"gpt_image_2_5", "auto", map[string]any{"resolution": 2048}},
		{"gpt_image_2_6", "auto", map[string]any{"aspect_ratio": []any{16, 9}}},
	} {
		in := imageInput{Model: tc.model, Prompt: "test", Size: tc.size, NativeSize: true, Params: tc.params}
		if err := in.validate(); err == nil {
			t.Errorf("accepted invalid dimensions: %+v", in)
		}
	}
}

func TestGPTImageNullableSizeAndFlareWire(t *testing.T) {
	s := newImageGatewayFixture(t, "gpt_image_2_6_flare")
	headers := http.Header{"Content-Type": {"application/json"}}
	url := "/v1/images/generations"
	model := `{"model":"gpt_image_2_6_flare","prompt":"test",`
	for _, fields := range []string{`"size":null`, `"params":{"size":null}`} {
		s.request("POST", url, "owner-key", headers, strings.NewReader(model+fields+"}"), 200)
		if p := <-s.params; p["size"] != nil || p["resolution"] != nil {
			t.Fatalf("null size changed the model defaults: %#v", p)
		}
	}
	s.request("POST", url, "owner-key", headers, strings.NewReader(model+`"size":"2048x1152"}`), 200)
	p := <-s.params
	if p["model"] != "gpt_image_2_6_flare" || p["size"] != "2048x1152" || p["resolution"] != "2k" {
		t.Fatalf("missing Flare wire dimensions: %#v", p)
	}
	res := s.request("POST", url, "owner-key", headers, strings.NewReader(model+`"size":"2048x1152","resolution":"1k"}`), 400)
	if res.header.Get("X-Request-ID") != "" || s.submissions.Load() != 3 {
		t.Fatal("invalid tier reserved or submitted a generation")
	}
	// Other models retain the existing string-only size contract.
	if _, err := parseImageFields(map[string]any{"model": "another_model", "size": nil}); err == nil {
		t.Fatal("unexpected nullable size for another model")
	}
	for _, id := range []string{"gpt_image_2_6", "image_2_6"} {
		null, err := parseImageFields(map[string]any{"model": id, "size": nil})
		omitted, _ := parseImageFields(map[string]any{"model": id})
		if err != nil || !reflect.DeepEqual(null, omitted) {
			t.Fatalf("%s null size disagrees with omitted size", id)
		}
	}
}
