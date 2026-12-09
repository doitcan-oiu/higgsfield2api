package service

import (
	"bytes"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNativeJSONBoundsBeforeMaterializingParams(t *testing.T) {
	for _, tc := range []struct{ name, raw string }{
		{"array nodes", `{"options":[` + strings.Repeat(`0,`, maxNativeNodes) + `0]}`},
		{"key length", `{"` + strings.Repeat("k", maxNativeKeyBytes+1) + `":1}`},
		{"ordinary text", `{"prompt":"` + strings.Repeat("p", maxNativeTextBytes+1) + `"}`},
		{"number literal", `{"seed":` + strings.Repeat("9", 129) + `}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := decodeNativeJSON(strings.NewReader(tc.raw)); err == nil {
				t.Fatal("accepted excessive JSON")
			}
		})
	}
	// Base64 media strings legitimately exceed the normal text parameter limit.
	data := strings.Repeat("YQ==", maxNativeTextBytes/4+1)
	got, err := decodeNativeJSON(strings.NewReader(`{"medias":[{"role":"video_references","data":"` + data + `"}],"params":{"seed":9007199254740993}}`))
	if err != nil || got["medias"] == nil {
		t.Fatal("rejected bounded media payload", err)
	}
	// Deeply nested duplicate/ref controls are still checked before any generation.
	if _, err := decodeNativeJSON(strings.NewReader(`{"params":{"options":{"seed":1,"seed":2}}}`)); err == nil {
		t.Fatal("lost duplicate protection")
	}
	if err := validateNativeParams(map[string]any{"num_samples": 2}); err == nil {
		t.Fatal("accepted multiple samples")
	}
	if err := validateNativeParams(map[string]any{"num_samples": 1}); err != nil {
		t.Fatal(err)
	}
}

func TestNativeVideoMultipartTextBounds(t *testing.T) {
	for _, tc := range []struct {
		name      string
		fields    int
		fieldSize int
		key       string
	}{
		{"field count", maxNativeFormFields + 1, 1, ""},
		{"text bytes", 6, 100 << 10, ""},
		{"key length", 1, 1, strings.Repeat("k", maxNativeKeyBytes+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body bytes.Buffer
			form := multipart.NewWriter(&body)
			for i := 0; i < tc.fields; i++ {
				key := tc.key
				if key == "" {
					key = fmt.Sprintf("field_%d", i)
				}
				if err := form.WriteField(key, strings.Repeat("x", tc.fieldSize)); err != nil {
					t.Fatal(err)
				}
			}
			_ = form.Close()
			req := httptest.NewRequest(http.MethodPost, "/v1/videos", &body)
			req.Header.Set("Content-Type", form.FormDataContentType())
			if _, err := readInput(httptest.NewRecorder(), req); err == nil {
				t.Fatal("accepted excessive multipart text")
			}
		})
	}
}
