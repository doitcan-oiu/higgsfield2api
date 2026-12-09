package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func readJobExchange(t *testing.T, g *gateway, id string, status int) jobExchangeDetail {
	t.Helper()
	r := httptest.NewRequest("GET", "/admin/api/jobs/"+id+"/exchange", nil)
	w := httptest.NewRecorder()
	(&console{g: g}).routes().ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("GET exchange: %d, want %d", w.Code, status)
	}
	var detail jobExchangeDetail
	if status == 200 {
		if err := json.Unmarshal(w.Body.Bytes(), &detail); err != nil {
			t.Fatal(err)
		}
	}
	return detail
}

func TestJobExchangeVideoSubmissionAndFinalStatus(t *testing.T) {
	s := newVideoSystem(t)
	body := `{"prompt":"云海","model":"seedance_2_5","seconds":"5","size":"1280x720","params":{"options":{"private_key":"private-fixture","proxy_authorization":"Basic private-fixture","reference":"` + strings.Repeat("QUJD", 64) + `"}}}`
	reply := s.postJSON("owner-key", "private-idem", body, 200)
	id := reply.header.Get("X-Request-ID")
	detail := readJobExchange(t, &s.g, id, 200)
	for _, value := range []string{"云海", "1280x720", "application/json", "/v1/videos"} {
		if !strings.Contains(string(detail.Request), value) {
			t.Fatalf("request missing %q: %s", value, detail.Request)
		}
	}
	if !strings.Contains(string(detail.Response), `"status":"queued"`) || string(detail.StatusResponse) != "null" {
		t.Fatal("wrong initial video exchange", string(detail.Response), string(detail.StatusResponse))
	}
	if err := s.g.store.Update(t.Context(), "owner", id, JobState{Status: "completed", ResultURL: "https://private.invalid/path?token=secret"}); err != nil {
		t.Fatal(err)
	}
	s.request("GET", "/v1/videos/"+id, "owner-key", nil, nil, 200)
	s.postJSON("owner-key", "private-idem", body, 200)
	final := readJobExchange(t, &s.g, id, 200)
	if !bytes.Equal(final.Request, detail.Request) || !bytes.Equal(final.Response, detail.Response) || !strings.Contains(string(final.StatusResponse), `"status":"completed"`) {
		t.Fatal("replay or poll changed the initial submission", string(final.StatusResponse))
	}
	all := string(final.Request) + string(final.Response) + string(final.StatusResponse)
	for _, secret := range []string{"owner-key", "private-idem", "private.invalid", "private-fixture", "QUJD"} {
		if strings.Contains(all, secret) {
			t.Fatalf("exchange exposed %s", secret)
		}
	}
	// Existing jobs still have full task metadata and explicitly absent snapshots.
	legacy, _, err := s.g.store.Reserve(t.Context(), Job{ID: "video_old", OwnerID: "owner"}, "", "digest", []string{"a"}, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	old := readJobExchange(t, &s.g, legacy.ID, 200)
	if string(old.Request) != "null" || string(old.Response) != "null" {
		t.Fatal("historical exchange was fabricated")
	}
	readJobExchange(t, &s.g, "missing", 404)
	if err := s.g.deleteJob(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	readJobExchange(t, &s.g, id, 404)
	var count int
	if err := s.g.store.db.QueryRow("SELECT count(*) FROM job_exchanges WHERE job_id=?", id).Scan(&count); err != nil || count != 0 {
		t.Fatal("deleted task retained its snapshots", count, err)
	}
}

func TestJobExchangeImageMediaAndFailure(t *testing.T) {
	s := newImageGatewayFixture(t)
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	if err := w.WriteField("prompt", "edit the reference"); err != nil {
		t.Fatal(err)
	}
	part, err := w.CreateFormFile("image", "local-file-name.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(s.reference); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	reply := s.request("POST", "/v1/images/edits", "owner-key", http.Header{"Content-Type": {w.FormDataContentType()}}, &buf, 200)
	detail := readJobExchange(t, &s.g, reply.header.Get("X-Request-ID"), 200)
	for _, snapshot := range [][]byte{detail.Request, detail.Response} {
		if !bytes.Contains(snapshot, []byte(fmt.Sprintf(`"size_bytes":%d`, len(s.reference)))) || !bytes.Contains(snapshot, []byte("image/png")) {
			t.Fatalf("missing image metadata: %s", snapshot)
		}
		if bytes.Contains(snapshot, []byte(base64.StdEncoding.EncodeToString(s.reference))) || bytes.Contains(snapshot, []byte("local-file-name")) {
			t.Fatal("copied media or filename to log")
		}
	}
	post := func(body string, status int) jobExchangeDetail {
		t.Helper()
		reply := s.request("POST", "/v1/images/generations", "owner-key", http.Header{"Content-Type": {"application/json"}}, strings.NewReader(body), status)
		return readJobExchange(t, &s.g, reply.header.Get("X-Request-ID"), 200)
	}
	link := post(`{"prompt":"cloud","response_format":"url","output_format":"jpeg","output_compression":72}`, 200)
	if !bytes.Contains(link.Request, []byte(`"output_compression":72`)) || !bytes.Contains(link.Response, []byte("/content")) || bytes.Contains(link.Response, []byte("sig=")) {
		t.Fatal("expected original options and sanitized signed link", string(link.Request), string(link.Response))
	}
	failed := post(`{"prompt":"upstream rejection"}`, 402)
	if !bytes.Contains(failed.Response, []byte(`"status":402`)) || !bytes.Contains(failed.Response, []byte(`"error":`)) {
		t.Fatal("missing public API failure", string(failed.Response))
	}
}

func TestJobExchangeLimitsAndRedaction(t *testing.T) {
	ex := &submissionExchange{}
	r := httptest.NewRequest("POST", "/v1/videos?secret=private", nil)
	r = r.WithContext(context.WithValue(r.Context(), exchangeContextKey{}, ex))
	body := map[string]any{
		"prompt": "look at https://user:private@media.example/file?sig=private#private with Bearer private",
		"params": map[string]any{"seed": json.Number("9223372036854775807"), "Client_Secret": "private"},
		"medias": []any{map[string]any{"role": "image", "data": strings.Repeat("private", 30000)}},
	}
	recordRequest(r, body, nil)
	if strings.Contains(ex.request, "private") || !strings.Contains(ex.request, "9223372036854775807") || !strings.Contains(ex.request, "media.example/file") {
		t.Fatal("redaction or numeric precision")
	}
	for i := range 20 {
		body[fmt.Sprint(i)] = strings.Repeat("测", 12000)
	}
	recordRequest(r, body, nil)
	if !json.Valid([]byte(ex.request)) || len(ex.request) > maxExchangeBytes || !strings.Contains(ex.request, "truncated") {
		t.Fatal("oversized request snapshot", len(ex.request))
	}
}
