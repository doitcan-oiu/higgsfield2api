package service

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"testing"
)

func TestGPTImageEditReferenceRoles(t *testing.T) {
	for _, model := range []string{"gpt_image_2_5", "gpt_image_2_6", "gpt_image_2_6_flare"} {
		t.Run(model, func(t *testing.T) {
			s := newImageGatewayFixture(t, model)
			edit := func(fields []string, key string) recordedResponse {
				t.Helper()
				var body bytes.Buffer
				form := multipart.NewWriter(&body)
				if err := form.WriteField("model", model); err != nil {
					t.Fatal(err)
				}
				if err := form.WriteField("prompt", "edit"); err != nil {
					t.Fatal(err)
				}
				for _, field := range fields {
					part, err := form.CreateFormFile(field, "img.png")
					if err != nil {
						t.Fatal(err)
					}
					if _, err = part.Write(s.reference); err != nil {
						t.Fatal(err)
					}
				}
				if err := form.Close(); err != nil {
					t.Fatal(err)
				}
				headers := http.Header{"Content-Type": {form.FormDataContentType()}, "Idempotency-Key": {key}}
				return s.request("POST", "/v1/images/edits", "owner-key", headers, &body, 200)
			}
			assertRefs := func(want int) {
				t.Helper()
				refs := (<-s.params)["medias"].([]any)
				if len(refs) != want {
					t.Fatalf("got %d references, want %d", len(refs), want)
				}
				for _, ref := range refs {
					row := ref.(map[string]any)
					if row["role"] != "image" || row["value"] != "ref" || row["data"] != nil {
						t.Fatalf("unexpected upstream reference: %v", row)
					}
				}
			}
			first := edit([]string{"image"}, "single")
			assertRefs(1)
			replay := edit([]string{"image[]"}, "single")
			if first.header.Get("X-Request-ID") != replay.header.Get("X-Request-ID") || s.uploads.Load() != 1 || s.submissions.Load() != 1 {
				t.Fatal("single-image alias replay repeated the edit")
			}
			// Existing single-file edits hashed Reference, before canonicalizing
			// roles for the upstream transport.
			wantDigest, err := generationDigest(imageInput{Model: model, Prompt: "edit", Size: "auto", Quality: "auto", Background: "auto", Reference: s.reference})
			if err != nil {
				t.Fatal(err)
			}
			var storedDigest string
			if err := s.g.store.db.QueryRow("SELECT request_digest FROM jobs WHERE id=?", first.header.Get("X-Request-ID")).Scan(&storedDigest); err != nil || storedDigest != wantDigest {
				t.Fatal("historical single-image idempotency representation changed", err)
			}
			edit([]string{"image[]", "image_references"}, "multi")
			assertRefs(2)

			refs := make([]VideoMedia, 16)
			for i := range refs {
				refs[i] = VideoMedia{Role: "image_references", Data: s.reference}
			}
			post := func(refs []VideoMedia, params map[string]any, status int) {
				t.Helper()
				body, err := json.Marshal(map[string]any{"model": model, "prompt": "edit", "medias": refs, "params": params})
				if err != nil {
					t.Fatal(err)
				}
				s.request("POST", "/v1/images/generations", "owner-key", http.Header{"Content-Type": {"application/json"}}, bytes.NewReader(body), status)
			}
			post(refs, map[string]any{}, 200)
			assertRefs(16)
			post(append(refs, refs[0]), map[string]any{}, 400)
			post([]VideoMedia{{Role: "image_references", Data: nativeTestMP4("isom", 3)}}, map[string]any{}, 400)
			post([]VideoMedia{{Role: "style_image", Data: s.reference}}, map[string]any{}, 400)
			if model != "gpt_image_2_5" {
				post(refs[:1], map[string]any{"output_format": "svg"}, 400)
			}
			var jobs int
			if err := s.g.store.db.QueryRow("SELECT count(*) FROM jobs").Scan(&jobs); err != nil || jobs != 3 || s.uploads.Load() != 19 || s.submissions.Load() != 3 {
				t.Fatalf("invalid references created a job or uploaded media: jobs=%d uploads=%d submissions=%d err=%v", jobs, s.uploads.Load(), s.submissions.Load(), err)
			}
			if model != "gpt_image_2_5" {
				post(refs[:1], map[string]any{"output_format": "gif"}, 200)
				assertRefs(1)
			}
		})
	}
}
