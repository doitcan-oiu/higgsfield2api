package service

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestImageResponseOptionsRejectedBeforeGenerationOrEdit(t *testing.T) {
	s := newImageGatewayFixture(t)
	for _, tc := range []struct {
		key  string
		val  any
		want string
	}{
		{"params", map[string]any{"n": 1}, "n must be a top-level"},
		{"params", map[string]any{"response_format": "url"}, "response_format must be a top-level"},
		{"params", map[string]any{"output_compression": 72}, "output_compression must be a top-level"},
		{"params", map[string]any{"stream": false}, "stream must be a top-level"},
		{"params", map[string]any{"partial_images": 0}, "partial_images must be a top-level"},
		{"params", map[string]any{"user": "requestor"}, "user must be a top-level"},
		{"n", 2, "n must be 1"},
		{"stream", true, "non-streaming"},
		{"partial_images", 1, "non-streaming"},
		{"response_format", "other", "b64_json or url"},
		{"output_compression", 72, "requires jpeg"},
		{"output_format", "webp", "params.output_format"},
		{"output_format", "gif", "params.output_format"},
		{"output_format", "svg", "params.output_format"},
	} {
		data, err := json.Marshal(map[string]any{"prompt": "image", tc.key: tc.val})
		if err != nil {
			t.Fatal(err)
		}
		generated := s.request("POST", "/v1/images/generations", "owner-key", http.Header{"Content-Type": {"application/json"}}, bytes.NewReader(data), 400)
		var form bytes.Buffer
		w := multipart.NewWriter(&form)
		text, ok := tc.val.(string)
		if !ok {
			value, err := json.Marshal(tc.val)
			if err != nil {
				t.Fatal(err)
			}
			text = string(value)
		}
		if err := w.WriteField(tc.key, text); err != nil {
			t.Fatal(err)
		}
		if err := w.WriteField("prompt", "image"); err != nil {
			t.Fatal(err)
		}
		part, err := w.CreateFormFile("image", "input.png")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = part.Write(s.reference); err != nil {
			t.Fatal(err)
		}
		if err = w.Close(); err != nil {
			t.Fatal(err)
		}
		edited := s.request("POST", "/v1/images/edits", "owner-key", http.Header{"Content-Type": {w.FormDataContentType()}}, &form, 400)
		if !strings.Contains(string(generated.body), tc.want) || !strings.Contains(string(edited.body), tc.want) {
			t.Errorf("%s=%v: generation %s, edit %s", tc.key, tc.val, generated.body, edited.body)
		}
	}
	if s.submissions.Load() != 0 || s.uploads.Load() != 0 {
		t.Fatal("invalid delivery options reached upstream")
	}
}

func TestImageExplicitNativeDeliveryWithSVG(t *testing.T) {
	s := newImageGatewayFixture(t, "native_image_model")
	const svg = `<svg xmlns="http://www.w3.org/2000/svg" width="15" height="9"/>`
	s.g.media = &http.Client{Transport: mediaTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(svg))}, nil
	})}
	headers := http.Header{"Content-Type": {"application/json"}, "Idempotency-Key": {"same-generation"}}
	body := `{"model":"native_image_model","prompt":"lake","n":1,"stream":false,"partial_images":0,"user":"first","params":{"output_format":"svg"},"output_format":"native"}`
	res := s.request("POST", "/v1/images/generations", "owner-key", headers, strings.NewReader(body), 200)
	b64 := readImageFixtureResponse(t, res.body).Data[0].B64
	decoded, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || string(decoded) != svg || !bytes.Contains(res.body, []byte(`"mime_type":"image/svg+xml"`)) {
		t.Fatal("native Base64 lost the SVG or its MIME type", err)
	}
	params := <-s.params
	if params["output_format"] != "svg" {
		t.Fatalf("incorrect model-native output format: %v", params["output_format"])
	}
	for _, key := range []string{"n", "stream", "partial_images", "user", "response_format", "output_compression"} {
		if _, sent := params[key]; sent {
			t.Fatalf("sent client field %s to the model", key)
		}
	}
	body = strings.Replace(body, `"user":"first"`, `"user":"second","response_format":"url"`, 1)
	res = s.request("POST", "/v1/images/generations", "owner-key", headers, strings.NewReader(body), 200)
	u, err := url.Parse(readImageFixtureResponse(t, res.body).Data[0].URL)
	if err != nil || u.Query().Get("sig") == "" {
		t.Fatal("missing signed native URL", err)
	}
	asset := s.request("GET", u.RequestURI(), "", nil, nil, 200)
	if s.submissions.Load() != 1 || string(asset.body) != svg || asset.header.Get("Content-Type") != "image/svg+xml" || !strings.HasPrefix(asset.header.Get("Content-Disposition"), "attachment") {
		t.Fatal("signed native download did not preserve the original SVG and safe download headers")
	}
}

func TestImageResponseOptionTypesAndCompressionBounds(t *testing.T) {
	for _, tc := range []struct {
		fields string
		ok     bool
	}{
		{`{"output_format":"jpeg","output_compression":0}`, true},
		{`{"output_format":"jpeg","output_compression":100}`, true},
		{`{"output_format":"jpeg","output_compression":-1}`, false},
		{`{"output_format":"jpeg","output_compression":101}`, false},
		{`{"output_format":"jpeg","output_compression":1.5}`, false},
		{`{"output_format":"native","output_compression":0}`, false},
		{`{"user":{"id":"abc"}}`, false},
		{`{"stream":"false"}`, false},
		{`{"partial_images":0.5}`, false},
		{`{"n":"1"}`, false},
		{`{"output_format":"jpeg","params":{"output_format":"GIF"}}`, false},
		{`{"output_format":"native","params":{"output_format":"gif"}}`, true},
	} {
		fields, err := decodeNativeJSON(strings.NewReader(tc.fields))
		if err != nil {
			t.Fatal(err)
		}
		f, err := parseImageFields(fields)
		if err == nil {
			_, err = f.output()
		}
		if (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want valid=%v", tc.fields, err, tc.ok)
		}
	}
}
