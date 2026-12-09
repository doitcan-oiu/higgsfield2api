package service

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestGPTImageModelOptionsOnWire(t *testing.T) {
	for _, tc := range []struct {
		model, fields string
		want          map[string]any
		absent        []string
	}{
		{"gpt_image_2_5", `"quality":"max","background":null,"variant":"sunburst","size":"2048x1152","batch_size":1`,
			map[string]any{"quality": "max", "background": nil, "variant": "sunburst", "resolution": "2k", "aspect_ratio": "16:9"}, []string{"batch_size", "size"}},
		{"gpt_image_2_5", `"params":{"quality":"auto","background":"opaque","variant":"flare"}`,
			map[string]any{"variant": "flare", "background": "opaque"}, []string{"quality"}},
		{"gpt_image_2_6", `"params":{"output_format":"gif","frame_count":64,"frame_duration_ms":20,"quality":"auto","background":"transparent","batch_size":1}`,
			map[string]any{"output_format": "gif", "frame_count": float64(64), "frame_duration_ms": float64(20), "quality": "auto", "background": "transparent", "batch_size": float64(1)}, []string{"variant"}},
		{"gpt_image_2_6_flare", `"params":{"output_format":"webp","quality":"xhigh","background":"auto"}`,
			map[string]any{"output_format": "webp", "quality": "xhigh", "background": "auto"}, []string{"variant", "frame_count"}},
	} {
		t.Run(tc.model, func(t *testing.T) {
			s := newImageGatewayFixture(t, tc.model)
			// A URL receipt lets us inspect submission parameters independently
			// of the fake provider's media bytes.
			body := `{"model":"` + tc.model + `","prompt":"lake","response_format":"url",` + tc.fields + `}`
			s.request("POST", "/v1/images/generations", "owner-key", http.Header{"Content-Type": {"application/json"}}, strings.NewReader(body), 200)
			params := <-s.params
			for key, want := range tc.want {
				if got, ok := params[key]; !ok || got != want {
					t.Errorf("%s: got %v, present=%t, want %v", key, got, ok, want)
				}
			}
			for _, key := range tc.absent {
				if _, ok := params[key]; ok {
					t.Errorf("unexpected outgoing field %s", key)
				}
			}
		})
	}
}

func TestGPTImageInvalidModelOptionsNeverReserve(t *testing.T) {
	s := newImageGatewayFixture(t)
	for _, tc := range []struct{ model, fields, field string }{
		{"gpt_image_2_5", `"quality":95`, "quality"},
		{"gpt_image_2_5", `"quality":"best"`, "quality"},
		{"gpt_image_2_5", `"background":"white"`, "background"},
		{"gpt_image_2_5", `"variant":"other"`, "variant"},
		{"gpt_image_2_5", `"params":{"output_format":"gif"}`, "output_format"},
		{"gpt_image_2_5", `"frame_count":9`, "frame_count"},
		{"gpt_image_2_6", `"quality":null`, "quality"},
		{"gpt_image_2_6", `"variant":"flare"`, "gpt_image_2_6_flare"},
		{"gpt_image_2_6", `"params":{"output_format":"jpg"}`, "output_format"},
		{"gpt_image_2_6", `"frame_count":2`, "frame_count"},
		{"gpt_image_2_6", `"params":{"output_format":"gif","frame_count":2.0000000000000000001}`, "frame_count"},
		{"gpt_image_2_6", `"params":{"output_format":"gif","frame_duration_ms":"200"}`, "frame_duration_ms"},
		{"gpt_image_2_6", `"params":{"output_format":"gif","frame_duration_ms":2001}`, "frame_duration_ms"},
		{"gpt_image_2_6_flare", `"params":{"output_format":"gif","frame_count":65}`, "frame_count"},
		{"gpt_image_2_6_flare", `"params":{"batch_size":1.0000000000000000001}`, "count"},
	} {
		t.Run(tc.model+"/"+tc.fields, func(t *testing.T) {
			body := `{"model":"` + tc.model + `","prompt":"lake",` + tc.fields + `}`
			res := s.request("POST", "/v1/images/generations", "owner-key", http.Header{"Content-Type": {"application/json"}}, strings.NewReader(body), 400)
			if !strings.Contains(string(res.body), tc.field) {
				t.Fatalf("missing %s in %s", tc.field, res.body)
			}
		})
	}
	var count int
	if err := s.g.store.db.QueryRow("SELECT count(*) FROM jobs").Scan(&count); err != nil || count != 0 || s.submissions.Load() != 0 {
		t.Fatalf("invalid request reserved or submitted a job: count=%d err=%v", count, err)
	}
}

func TestGPTImageDeclaredQualityAndGIFLimits(t *testing.T) {
	for _, model := range []string{"gpt_image_2_5", "gpt_image_2_6", "gpt_image_2_6_flare"} {
		for _, quality := range []string{"low", "medium", "high", "xhigh", "max", "auto"} {
			p := imageInput{Model: model, Params: map[string]any{"quality": quality}}
			if err := p.validate(); err != nil {
				t.Fatalf("%s quality=%s: %v", model, quality, err)
			}
		}
	}
	for _, params := range []map[string]any{
		{"output_format": "gif", "frame_count": json.Number("2.0"), "frame_duration_ms": json.Number("2e3")},
		{"output_format": "gif", "frame_count": 64, "frame_duration_ms": 20},
		{"output_format": "png", "frame_count": nil, "frame_duration_ms": nil, "background": nil},
	} {
		p := imageInput{Model: "gpt_image_2_6", Params: params}
		if err := p.validate(); err != nil {
			t.Fatal(params, err)
		}
	}
}
