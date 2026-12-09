//go:build linux

package service

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// The test binary can serve as the actual unprivileged child, exercising the
// same inherited socket, numeric credentials and HTTP handler as production.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "pool-child" && os.Getenv("H2_POOL_CHILD") == "1" {
		if err := servePoolChild(context.Background(), isolationTestHandler); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// Exercise the real worker and account HOME under its assigned Linux UID.
type isolationProbe struct{ *mcpEngine }

func (p isolationProbe) Balance(ctx context.Context, a Account) (json.RawMessage, error) {
	route, _ := ctx.Value(upstreamProxyKey{}).(string)
	expected := ""
	sibling := "1"
	if a.ID == "a" {
		expected = "http://account-a.example.test:8080"
		sibling = "2"
	}
	if route != expected || os.Getenv("WORKER_POOL_TOKEN") != "" {
		return nil, fmt.Errorf("worker isolation check failed")
	}
	other := filepath.Join(filepath.Dir(a.Home), sibling)
	if _, err := os.ReadDir(other); !os.IsPermission(err) && !os.IsNotExist(err) {
		return nil, fmt.Errorf("unexpected sibling directory access")
	}
	marker := filepath.Join(a.Home, "marker")
	_, err := os.Stat(marker)
	repeat := err == nil
	if !repeat {
		if err := os.WriteFile(marker, nil, 0600); err != nil {
			return nil, err
		}
		private := filepath.Join(a.Home, "private")
		nested := filepath.Join(private, "nested")
		if err := os.MkdirAll(nested, 0700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(nested, "secret"), []byte("fixture"), 0600); err != nil {
			return nil, err
		}
		if err := os.Symlink(other, filepath.Join(a.Home, "sibling-link")); err != nil {
			return nil, err
		}
		if err := os.Chmod(private, 0000); err != nil {
			return nil, err
		}
	}
	return json.Marshal(map[string]any{"uid": os.Getuid(), "gid": os.Getgid(), "repeat": repeat})
}

func isolationTestHandler(a Account, token string) http.Handler {
	e := newMCPEngine(a)
	return newWorkerHandler(isolationProbe{e}, a, token, &workerAccounts{provider: e, auth: e.auth})
}

func TestPoolRegistrationIsolationAndRestart(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires Linux container UID 0 and CHOWN, SETUID, SETGID, KILL capabilities")
	}
	dir, err := os.MkdirTemp("", "h2pool-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if err = os.Chmod(dir, 0711); err != nil {
		t.Fatal(err)
	}
	// Go normally puts test binaries below a root-only build directory.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(exe)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	testExe := filepath.Join(dir, "child")
	dst, err := os.OpenFile(testExe, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0755)
	if err != nil {
		t.Fatal(err)
	}
	_, copyErr := io.Copy(dst, src)
	closeErr := dst.Close()
	if copyErr != nil || closeErr != nil {
		t.Fatal(copyErr, closeErr)
	}
	const token = "pool-test-token-private-local-only"
	t.Setenv("WORKER_POOL_TOKEN", token)
	root := filepath.Join(dir, "pool")
	open := func() *processPool {
		t.Helper()
		p, err := openProcessPool(root, token, 2, 1)
		if err != nil {
			t.Fatal(err)
		}
		p.exe = testExe
		return p
	}
	p := open()
	defer func() { p.close() }()
	request := func(method, path, id, key string) *httptest.ResponseRecorder {
		var body io.Reader
		if method == http.MethodPost && strings.HasSuffix(path, "/internal/jobs") {
			body = strings.NewReader(`{"prompt":"test readiness"}`)
		}
		req := httptest.NewRequest(method, "http://pool"+path, body)
		req.Header.Set("X-Worker-ID", id)
		req.Header.Set("Authorization", "Bearer "+key)
		if id == "a" && path == "/accounts/a/internal/balance" {
			req.Header.Set(upstreamProxyHeader, base64.RawStdEncoding.EncodeToString([]byte("http://account-a.example.test:8080")))
		}
		resp := httptest.NewRecorder()
		p.ServeHTTP(resp, req)
		return resp
	}
	check := func(method, path, id, key string, want int) []byte {
		t.Helper()
		resp := request(method, path, id, key)
		if resp.Code != want {
			t.Fatalf("%s %s: status %d, want %d: %s", method, path, resp.Code, want, resp.Body.String())
		}
		return resp.Body.Bytes()
	}
	check("PUT", "/accounts/a", "a", "wrong", 401)
	check("PUT", "/accounts/a", "b", token, 404)
	check("GET", "/accounts/a/internal/account", "a", token, 404)
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := request("PUT", "/accounts/a", "a", token)
			if r.Code != 200 {
				t.Errorf("duplicate registration returned %d", r.Code)
			}
		}()
	}
	wg.Wait()
	check("PUT", "/accounts/b", "b", token, 200)
	check("PUT", "/accounts/c", "c", token, 409)
	check("PUT", "/accounts/a", "a", token, 200)
	if _, err := openProcessPool(root, token, 2, 1); err == nil {
		t.Fatal("second supervisor could open registered homes")
	}
	for i, id := range []string{"a", "b", "a"} {
		raw := check("GET", "/accounts/"+id+"/internal/balance", id, token, 200)
		var status struct {
			Uid, Gid int
			Repeat   bool
		}
		if err := json.Unmarshal(raw, &status); err != nil {
			t.Fatal(err)
		}
		expect := poolFirstUID
		if id == "b" {
			expect++
		}
		if status.Uid != expect || status.Gid != expect || status.Repeat != (i == 2) {
			t.Fatalf("principal mismatch: %+v", status)
		}
		p.mu.Lock()
		count := len(p.children)
		p.mu.Unlock()
		if count != 1 {
			t.Fatalf("unexpected live child count %d", count)
		}
	}
	for _, id := range []string{"a", "b"} {
		n, err := p.ordinal(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		st, err := os.Stat(p.home(n))
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0700 || int(st.Sys().(*syscall.Stat_t).Uid) != poolFirstUID+n-1 {
			t.Fatal("home permissions mismatch")
		}
	}
	p.close()
	p = open()
	b := check(http.MethodGet, "/accounts/a/internal/balance", "a", token, 200)
	if !strings.Contains(string(b), fmt.Sprintf(`"uid":%d`, poolFirstUID)) || !strings.Contains(string(b), `"repeat":true`) {
		t.Fatalf("lost account after restart: %s", b)
	}
	// An account which has not logged in cannot reach the paid create call.
	check("POST", "/accounts/a/internal/jobs", "a", token, 503)

	n, err := p.ordinal(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	oldHome := p.home(n)
	p.mu.Lock()
	original := p.children["a"]
	p.mu.Unlock()
	if original == nil {
		t.Fatal("missing account process")
	}
	check("DELETE", "/accounts/a", "a", "incorrect-pool-key", 401)
	check("DELETE", "/accounts/a", "b", token, 404)
	// Concurrent delete retries all finish only after the same retired home
	// is erased, including the mode-000 private tree. Its sibling survives.
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := request("DELETE", "/accounts/a", "a", token)
			if r.Code != 200 {
				t.Errorf("delete returned %d %s", r.Code, r.Body.String())
			}
		}()
	}
	wg.Wait()
	select {
	case <-original.done:
	default:
		t.Fatal("deletion returned with worker still running")
	}
	if _, err := os.Lstat(oldHome); !os.IsNotExist(err) {
		t.Fatalf("retired home still exists: %v", err)
	}
	check("GET", "/accounts/a/internal/account", "a", token, 404)
	check("PUT", "/accounts/a", "a", token, 410)
	check("DELETE", "/accounts/a", "a", token, 200)
	b = check("GET", "/accounts/b/internal/balance", "b", token, 200)
	if !strings.Contains(string(b), `"repeat":true`) {
		t.Fatal("deletion modified another account")
	}
	check("PUT", "/accounts/c", "c", token, 200)
	nc, err := p.ordinal(context.Background(), "c")
	if err != nil || nc <= 2 {
		t.Fatal("retired UID reused", nc, err)
	}
	check("GET", "/accounts/c/internal/balance", "c", token, 200)
	// Model a crash immediately after the durable retirement transaction.
	hash := sha256.Sum256([]byte("c"))
	if _, pending, err := p.fenceRemoval(context.Background(), "c", hash[:]); err != nil || !pending {
		t.Fatal("retirement not durable", err)
	}
	p.close()
	p = open()
	check("GET", "/accounts/c/internal/account", "c", token, 404)
	check("DELETE", "/accounts/c", "c", token, 200)
	if _, err := os.Lstat(p.home(nc)); !os.IsNotExist(err) {
		t.Fatal("startup did not resume credential removal", err)
	}
	check("PUT", "/accounts/c", "c", token, 410)
}
