package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConsoleSessionDataAndLiveSettings(t *testing.T) {
	db, err := openStore(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	cfg := config{PerAccount: 1, Global: 2, PollSeconds: 8}
	if err = db.InitPolicy(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	g := gateway{cfg: cfg, store: db, workers: map[string]remote{"a": {account: "a"}}, projects: map[[32]byte]project{sha256.Sum256([]byte("project-only")): {ID: "demo", Accounts: []string{"a"}}}}
	dir := t.TempDir()
	if err = os.WriteFile(filepath.Join(dir, "index.html"), []byte("<title>console</title>"), 0600); err != nil {
		t.Fatal(err)
	}
	key := "private-admin-fixture-key-for-test-only"
	handler, manager, err := buildConsole(&g, key, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	var cookie *http.Cookie
	call := func(method, path, body, origin string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "http://console.local"+path, strings.NewReader(body))
		if cookie != nil {
			r.AddCookie(cookie)
		}
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s got %d want %d: %s", method, path, w.Code, want, w.Body.String())
		}
		return w
	}
	call("GET", "/admin/", "", "", 200)
	call("GET", "/admin/api/jobs", "", "", 401)
	call("DELETE", "/admin/api/jobs/video_1", "", "", 401)
	call("GET", "/admin/api/settings/proxy", "", "", 401)
	call("POST", "/admin/api/session", `{"key":"project-only"}`, "", 401)
	reply := call("POST", "/admin/api/session", `{"key":"`+key+`"}`, "http://console.local", 200)
	cookie = reply.Result().Cookies()[0]
	call("DELETE", "/admin/api/jobs/video_1", "", "http://external.test", 403)
	if !cookie.HttpOnly || cookie.Path != "/admin/" || cookie.SameSite != http.SameSiteStrictMode {
		t.Fatal("incorrect cookie scope")
	}
	if _, _, err = db.Reserve(ctx, Job{ID: "video_1", OwnerID: "demo", AccountID: "a", Model: "seedance1_5", Seconds: "4", Size: "1280x720"}, "", "test", []string{"a"}, 1, 2); err != nil {
		t.Fatal(err)
	}
	if err = db.Submitted(ctx, "demo", "video_1", "private-upstream-id"); err != nil {
		t.Fatal(err)
	}
	if err = db.Update(ctx, "demo", "video_1", JobState{Status: "completed", ResultURL: "https://private.cdn/?signature=secret"}); err != nil {
		t.Fatal(err)
	}
	jobs := call("GET", "/admin/api/jobs?kind=video&status=completed&account=a&q=video_1", "", "", 200).Body.String()
	if !strings.Contains(jobs, "video_1") || strings.Contains(jobs, "private") || strings.Contains(jobs, "signature") {
		t.Fatalf("incorrect projection: %s", jobs)
	}
	if got := call("GET", "/admin/api/jobs?kind=image", "", "", 200).Body.String(); !strings.Contains(got, `"total":0`) || strings.Contains(got, "video_1") {
		t.Fatal("image page included video data:", got)
	}
	for _, filter := range []string{"kind=", "kind=audio", "kind=image&kind=video"} {
		call("GET", "/admin/api/jobs?"+filter, "", "", 400)
	}
	var o struct {
		Series  []any
		Metrics map[string]int
		ByKind  map[string]struct{ Total, Completed int }                `json:"by_kind"`
		Storage map[string]struct{ Files, Bytes, Pending, Retrying int } `json:"media_storage"`
	}
	if err = json.Unmarshal(call("GET", "/admin/api/overview?range=7d", "", "", 200).Body.Bytes(), &o); err != nil || len(o.Series) != 7 || o.Metrics["completed"] != 1 || o.Metrics["active"] != 0 {
		t.Fatalf("unexpected overview %+v %v", o, err)
	}
	if len(o.ByKind) != 2 || o.ByKind["video"].Completed != 1 || o.ByKind["image"].Total != 0 {
		t.Fatalf("unexpected overview by kind: %+v", o.ByKind)
	}
	if len(o.Storage) != 2 || o.Storage["video"].Files != 0 || o.Storage["image"].Pending != 0 {
		t.Fatalf("unexpected current media storage: %+v", o.Storage)
	}
	if _, err = db.db.Exec(`UPDATE jobs SET created_at=1 WHERE id='video_1';
		INSERT INTO media_archives(job_id,profile_id,ready,size_bytes)
		SELECT 'video_1',profile_id,1,4096 FROM media_settings WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	for _, period := range []string{"24h", "7d"} {
		payload := call("GET", "/admin/api/overview?range="+period, "", "", 200).Body.Bytes()
		if err = json.Unmarshal(payload, &o); err != nil || o.Metrics["total"] != 0 || o.Storage["video"].Files != 1 || o.Storage["video"].Bytes != 4096 {
			t.Fatalf("current storage for %s: %+v, %v", period, o, err)
		}
	}
	old := call("GET", "/admin/api/settings", "", "", 200).Body.String()
	var p configView
	if err = json.Unmarshal([]byte(old), &p); err != nil {
		t.Fatal(err)
	}
	p.PollSeconds = 11
	p.Disabled = []string{"a"}
	raw, _ := json.Marshal(p)
	call("PUT", "/admin/api/settings", string(raw), "https://other.example", 403)
	call("PUT", "/admin/api/settings", string(raw), "http://console.local", 200)
	call("PUT", "/admin/api/settings", old, "", 409)
	for _, event := range []string{"admin.login", "job.queued", "job.completed", "settings.updated"} {
		if got := call("GET", "/admin/api/logs?q="+event, "", "", 200).Body.String(); !strings.Contains(got, event) {
			t.Fatalf("missing audit event %s", event)
		}
	}
	call("GET", "/admin/api/accounts/missing", "", "", 404)
	globalProxy := "/admin/api/settings/proxy"
	accountProxy := "/admin/api/accounts/a/proxy"
	call("GET", "/admin/api/accounts/missing/proxy", "", "", 404)
	for path, mode := range map[string]string{globalProxy: "direct", accountProxy: "global"} {
		got := call("GET", path, "", "", 200).Body.String()
		if !strings.Contains(got, `"revision":0`) || !strings.Contains(got, `"mode":"`+mode+`"`) {
			t.Fatalf("wrong default for %s", path)
		}
	}
	payload := `{"mode":"private","url":"http://proxy-test-user:proxy-test-password@proxy.test:8080","revision":0}`
	call("PUT", globalProxy, payload, "https://other.example", 403)
	for _, body := range []string{
		call("PUT", globalProxy, payload, "", 200).Body.String(),
		call("GET", globalProxy, "", "", 200).Body.String(),
	} {
		if !strings.Contains(body, `"address":"http://proxy.test:8080"`) || !strings.Contains(body, `"configured":true`) || !strings.Contains(body, `"has_credentials":true`) || !strings.Contains(body, `"host":"proxy.test"`) || strings.Contains(body, "proxy-test-") {
			t.Fatal("proxy response was not correctly redacted")
		}
	}
	call("PUT", globalProxy, payload, "", 409)
	call("PUT", globalProxy, `{"mode":"private","url":"","connection":{},"revision":1}`, "", 400)
	call("PUT", globalProxy, `{"mode":"direct","connection":{},"revision":1}`, "", 400)
	anonymous := call("PUT", globalProxy, `{"mode":"private","connection":{"protocol":"socks5h","host":"::1","port":"1080","username":"","password":""},"revision":1}`, "", 200)
	if effective, err := db.effectiveUpstreamProxy(ctx, "a"); err != nil || effective != "socks5h://[::1]:1080" || !strings.Contains(anonymous.Body.String(), `"has_credentials":false`) {
		t.Fatal("structured replacement retained old credentials")
	}
	call("PUT", accountProxy, `{"mode":"direct","revision":0}`, "", 200)
	call("PUT", accountProxy, `{"mode":"private","url":"ftp://proxy-test-password@foo","revision":1}`, "", 400)
	call("PUT", globalProxy, `{"mode":"global","revision":2}`, "", 400)
	call("PUT", accountProxy, `{"mode":"direct"}`, "", 400)
	events := call("GET", "/admin/api/logs?q=proxy.updated", "", "", 200).Body.String()
	if !strings.Contains(events, "proxy.updated") || strings.Contains(events, "proxy-test-") || strings.Contains(events, "proxy.test") {
		t.Fatal("proxy audit events missing or disclosing proxy details")
	}
	// Bypass current writers to simulate error text persisted by an older gateway.
	if _, err = db.db.Exec(`UPDATE jobs SET error='Higgsfield timed out' WHERE id='video_1';
		INSERT INTO admin_events(event_time,level,event,message) VALUES(1,'warn','poll.retry','HIGGSFIELD timed out');
		UPDATE media_archives SET failures=1,last_error='Higgsfield timed out' WHERE job_id='video_1'`); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/admin/api/jobs", "/admin/api/logs?q=poll.retry", "/admin/api/jobs/video_1/media", "/admin/api/overview"} {
		body := call("GET", path, "", "", 200).Body.String()
		if !strings.Contains(body, "timed out") || strings.Contains(strings.ToLower(body), "higgsfield") {
			t.Errorf("%s did not return a neutral historical error", path)
		}
	}
	call("GET", "/admin/api/logs?limit=5000", "", "", 400)
	call("DELETE", "/admin/api/session", "", "", 200)
	call("GET", "/admin/api/overview", "", "", 401)
}
