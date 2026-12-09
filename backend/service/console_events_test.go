package service

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestConsoleDeletesOnlyRequestedEventsWithAdminSession(t *testing.T) {
	db, err := openStore(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := config{PerAccount: 1, Global: 1, PollSeconds: 5}
	if err = db.InitPolicy(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	g := gateway{cfg: cfg, store: db}
	const key = "test-only-admin-key-for-event-deletion"
	handler, accounts, err := buildConsole(&g, key, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer accounts.Close()
	const base = "/admin/api/logs/"
	var session *http.Cookie
	call := func(method, path, body, origin string, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "http://admin.test"+path, strings.NewReader(body))
		if session != nil {
			r.AddCookie(session)
		}
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: got %d want %d: %s", method, path, w.Code, status, w.Body.String())
		}
		return w
	}
	call("DELETE", base+"1", "", "", 401)
	call("POST", base+"delete", `{"ids":[1]}`, "", 401)
	login := call("POST", "/admin/api/session", `{"key":"`+key+`"}`, "http://admin.test", 200)
	session = login.Result().Cookies()[0]
	var ids []int64
	for _, name := range []string{"delete.first", "delete.second", "delete.third"} {
		if err := g.events.Record(t.Context(), "info", name, "test", "", ""); err != nil {
			t.Fatal(err)
		}
		var id int64
		if err := db.db.QueryRow("SELECT id FROM admin_events WHERE event=?", name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	body := func(ids []int64) string {
		encoded, err := json.Marshal(map[string][]int64{"ids": ids})
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	single := base + strconv.FormatInt(ids[0], 10)
	call("DELETE", single, "", "http://external.test", 403)
	call("POST", base+"delete", body(ids), "http://external.test", 403)
	for _, id := range []string{"0", "-1", "9223372036854775808", "x"} {
		call("DELETE", base+id, "", "", 400)
	}
	for _, invalid := range []string{`null`, `{}`, `{"ids":[]}`, `{"ids":[1,-1]}`, `{"ids":[1.5]}`, `{"ids":["1"]}`, `{"ids":[1],"extra":true}`, body(make([]int64, 101)), strings.Repeat(" ", 9000) + body(ids)} {
		call("POST", base+"delete", invalid, "", 400)
	}
	count := func(w *httptest.ResponseRecorder, want int64) {
		t.Helper()
		var reply struct {
			Deleted int64 `json:"deleted"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || reply.Deleted != want {
			t.Fatalf("expected %d rows deleted, got %s", want, w.Body.String())
		}
	}
	count(call("DELETE", single, "", "", 200), 1)
	count(call("DELETE", single, "", "", 200), 0)
	count(call("POST", base+"delete", body([]int64{ids[1], ids[1], ids[2], 99999}), "", 200), 2)
	count(call("POST", base+"delete", body(ids), "", 200), 0)
	var remaining int
	if err := db.db.QueryRow("SELECT count(*) FROM admin_events WHERE event IN ('admin.login','gateway.started')").Scan(&remaining); err != nil || remaining != 2 {
		t.Fatalf("other events changed: %d %v", remaining, err)
	}
}
