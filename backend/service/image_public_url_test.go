package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestPublicImageObjectDelivery(t *testing.T) {
	fixture := newImageGatewayFixture(t, "gpt_image_2_6")
	var objects sync.Map
	var reads, writes atomic.Int32
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, valid := strings.CutPrefix(r.URL.Path, "/images/")
		if !valid || r.Header.Get("Authorization") == "" {
			t.Errorf("unexpected storage request %s", r.URL.Path)
			w.WriteHeader(403)
			return
		}
		if r.Method == "PUT" {
			b, err := io.ReadAll(r.Body)
			if err != nil || http.DetectContentType(b) != r.Header.Get("Content-Type") {
				t.Errorf("invalid object upload %s: %v", key, err)
			}
			objects.Store(key, b)
			writes.Add(1)
			return
		}
		value, ok := objects.Load(key)
		if !ok {
			w.WriteHeader(404)
			return
		}
		b := value.([]byte)
		w.Header().Set("Content-Length", fmt.Sprint(len(b)))
		if r.Method == "GET" {
			reads.Add(1)
			_, _ = w.Write(b)
		}
	}))
	defer store.Close()
	ctx := context.Background()
	base := "https://images.example.test"
	on, off, rev := true, false, int64(1)
	_, err := fixture.g.store.updateMediaSettings(ctx, mediaSettingsChange{
		Revision: &rev, ProxyImages: &on, ProxyVideos: &off, Backend: "s3", PublicBaseURL: "https://gateway.example.test",
		S3: &mediaS3Change{Endpoint: store.URL, Region: "auto", Bucket: "images", PathStyle: true, AccessKey: "fixture-id", SecretKey: "fixture-secret", PublicObjectURL: &base},
	})
	if err != nil {
		t.Fatal(err)
	}
	// A JPEG source requires a real conversion for an explicit PNG response.
	var source bytes.Buffer
	if err := jpeg.Encode(&source, image.NewRGBA(image.Rect(0, 0, 6, 4)), nil); err != nil {
		t.Fatal(err)
	}
	var pngSource atomic.Bool
	fixture.g.media = &http.Client{Transport: mediaTransport(func(*http.Request) (*http.Response, error) {
		b := source.Bytes()
		if pngSource.Load() {
			b = fixture.reference
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(b))}, nil
	})}
	headers := http.Header{"Content-Type": {"application/json"}, "Idempotency-Key": {"photo"}}
	post := func(output string) imageFixtureResponse {
		body := `{"model":"image_2_6","prompt":"photo",` + output + `}`
		res := fixture.request("POST", "/v1/images/generations", "owner-key", headers, strings.NewReader(body), 200)
		return readImageFixtureResponse(t, res.body)
	}
	load := func(link string) []byte {
		t.Helper()
		key, ok := strings.CutPrefix(link, base+"/")
		b, exists := objects.Load(key)
		if !ok || !exists {
			t.Fatalf("URL does not point to a published bucket object: %s", link)
		}
		return b.([]byte)
	}
	native := post(`"response_format":"url"`).Data[0].URL
	if !bytes.Equal(load(native), source.Bytes()) || reads.Load() != 0 || writes.Load() != 1 {
		t.Fatal("native URL did not reuse the archived original")
	}
	urls := make([]string, 3)
	var callers sync.WaitGroup
	for i := range urls {
		callers.Add(1)
		go func() {
			defer callers.Done()
			urls[i] = post(`"output_format":"png","response_format":"url"`).Data[0].URL
		}()
	}
	callers.Wait()
	assertImageDimensions(t, load(urls[0]), "png", 6, 4)
	if urls[0] == native || urls[0] != urls[1] || urls[0] != urls[2] || reads.Load() != 1 || writes.Load() != 2 {
		t.Fatalf("PNG replays reprocessed the original: reads=%d writes=%d", reads.Load(), writes.Load())
	}
	jpegURL := post(`"response_format":"url","output_format":"jpeg","output_compression":60`).Data[0].URL
	assertImageDimensions(t, load(jpegURL), "jpeg", 6, 4)
	otherQuality := post(`"response_format":"url","output_format":"jpeg","output_compression":90`).Data[0].URL
	if otherQuality == jpegURL || native == jpegURL {
		t.Fatal("JPEG qualities shared an object")
	}
	b64 := post(`"response_format":"b64_json","output_format":"png"`).Data[0]
	b, err := base64.StdEncoding.DecodeString(b64.B64)
	if err != nil || b64.URL != "" {
		t.Fatal("base64 contract changed", err)
	}
	assertImageDimensions(t, b, "png", 6, 4)
	if fixture.submissions.Load() != 1 {
		t.Fatal("image conversion generated a new upstream job")
	}

	pngSource.Store(true)
	readsBeforeEdit, writesBeforeEdit := reads.Load(), writes.Load()
	var edit bytes.Buffer
	form := multipart.NewWriter(&edit)
	for k, v := range map[string]string{"model": "image_2_6", "prompt": "edit the reference", "response_format": "url", "output_format": "png"} {
		if err := form.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	ref, err := form.CreateFormFile("image", "ref.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = ref.Write(fixture.reference); err != nil {
		t.Fatal(err)
	}
	if err = form.Close(); err != nil {
		t.Fatal(err)
	}
	edited := fixture.request("POST", "/v1/images/edits", "owner-key", http.Header{"Content-Type": {form.FormDataContentType()}}, &edit, 200)
	editURL := readImageFixtureResponse(t, edited.body).Data[0].URL
	if !bytes.Equal(load(editURL), fixture.reference) || reads.Load() != readsBeforeEdit || writes.Load() != writesBeforeEdit+1 {
		t.Fatal("PNG edit unnecessarily reprocessed an archived PNG")
	}

	// Legacy jobs store their requested delivery dimensions in Size.
	job, err := fixture.g.store.Get(ctx, "owner", edited.header.Get("X-Request-ID"))
	if err != nil {
		t.Fatal(err)
	}
	job.Size = "1024x1024"
	resized, err := fixture.g.imageResponseURL(httptest.NewRequest("GET", "/", nil), job, imageOutput{format: "png", compression: 100})
	if err != nil || resized == editURL {
		t.Fatal("requested resize returned the original object", err)
	}
	assertImageDimensions(t, load(resized), "png", 1024, 1024)
}
