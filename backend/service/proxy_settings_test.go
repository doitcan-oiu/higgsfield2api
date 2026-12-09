package service

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUpstreamProxyAddress(t *testing.T) {
	for _, valid := range []string{
		"http://proxy", "https://proxy.test:443/", "socks5://[::1]:1080",
		"socks5h://test%40name:test%3Apass@host.docker.internal:1080", "https://user:p%20w@proxy.test",
	} {
		if _, err := parseUpstreamProxy(valid); err != nil {
			t.Errorf("valid %s URL rejected", strings.Split(valid, ":")[0])
		}
	}
	for _, invalid := range []string{
		"", ":8080", "host:80", "ftp://proxy", "http://:80", "http://unbracketed::1",
		"http://[not-ipv6]:80", "http://proxy:", "https://proxy:0", "http://proxy:65536",
		"http://proxy?q=1", "http://proxy?", "http://proxy/#", "http://proxy/extra",
		"http://user:ps%0Aw@proxy", "http://user:pw@proxy:abc", "https://user: pass@proxy",
	} {
		if _, err := parseUpstreamProxy(invalid); err != errProxyAddress {
			t.Errorf("invalid URL was accepted or raw parse error escaped")
		}
	}
}

func TestProxyConnectionFields(t *testing.T) {
	for _, v := range []struct {
		protocol, host, port, username, password, wantHost string
	}{
		{"HTTP", "proxy.example", "", "", "", "proxy.example"},
		{"https", "127.0.0.1", "8443", "user", "", "127.0.0.1"},
		{"socks5", "::1", "1080", "", "pass@#", "::1"},
		{"socks5h", "[2001:db8::1]", "", "用@户%2F", "p:/ %?#密", "2001:db8::1"},
	} {
		change := proxyChange{Mode: "private", Connection: &proxyConnection{proxyEndpoint{v.protocol, v.host, v.port}, v.username, v.password}}
		raw, err := change.replacement()
		if err != nil {
			t.Fatal(err)
		}
		u, err := parseUpstreamProxy(*raw)
		if err != nil || u.Scheme != strings.ToLower(v.protocol) || u.Hostname() != v.wantHost || u.Port() != v.port {
			t.Fatal("proxy endpoint did not round-trip")
		}
		pass, _ := u.User.Password()
		if u.User.Username() != v.username || pass != v.password || (u.User == nil) != (v.username == "" && v.password == "") {
			t.Fatal("proxy credentials did not round-trip")
		}
	}
	for _, end := range []proxyEndpoint{
		{"http", "", "80"}, {"https", "http://proxy", "80"}, {"https", "example:82", "80"},
		{"http", "user@proxy", ""}, {"http", "proxy/path", ""}, {"http", "proxy%2Fpath", ""},
		{"http", "host?query", ""}, {"http", "host#frag", ""}, {"http", "host\\path", ""},
		{"http", "[localhost]", ""}, {"http", "[::1]:443", ""}, {"http", "[::1", ""},
		{"ftp", "host", ""}, {"http", "host", "65536"}, {"http", "host", "0"},
		{"http", "host", "80/path"}, {"http", "host", "1e3"},
	} {
		change := proxyChange{Mode: "private", Connection: &proxyConnection{end, "fixture", "fixture"}}
		if _, err := change.replacement(); err != errProxyAddress {
			t.Errorf("invalid endpoint accepted: %+v", end)
		}
	}
}

func TestUpstreamProxyStorageAndResolution(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "jobs.db")
	db, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { db.Close() }()
	save := func(scope, mode string, replacement *string, revision int64) {
		t.Helper()
		if _, err := db.saveUpstreamProxy(ctx, scope, mode, replacement, revision); err != nil {
			t.Fatal(err)
		}
	}
	check := func(account, want string) {
		t.Helper()
		got, err := db.effectiveUpstreamProxy(ctx, account)
		if err != nil || got != want {
			t.Fatalf("unexpected effective route for %s (%v)", account, err)
		}
	}
	global := "http://global-test:global-secret@global.test:8081"
	private := "socks5h://account-test:account-secret@private.test:1080"
	global2 := "https://replacement.test:8443"
	check("a", "")
	save("", "private", &global, 0)
	save("private", "private", &private, 0)
	save("direct", "direct", nil, 0)
	check("new-account", global)
	check("private", private)
	check("direct", "")
	save("", "private", &global2, 1)
	check("new-account", global2)
	check("private", private)
	check("direct", "")
	save("private", "private", nil, 1)
	check("private", private)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	check("new-account", global2)
	check("private", private)
	check("direct", "")
	save("private", "global", nil, 2)
	v, err := readUpstreamProxy(ctx, db.db, "private")
	if err != nil || v.URL != "" || v.Mode != "global" {
		t.Fatal("leaving private mode did not clear its credentials")
	}
	check("private", global2)
	save("", "direct", nil, 2)
	check("new-account", "")
	check("private", "")

	// Two clients editing the same previously unconfigured account cannot both win.
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := db.saveUpstreamProxy(ctx, "a", "direct", nil, 0)
			results <- err
		}()
	}
	first, second := <-results, <-results
	if !((first == nil && errors.Is(second, ErrRevisionConflict)) || (second == nil && errors.Is(first, ErrRevisionConflict))) {
		t.Fatal("expected one successful save and one conflicting revision")
	}
	if _, err := db.db.Exec("INSERT INTO managed_accounts(id,created_at,state) VALUES ('removed',0,'deleted')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.saveUpstreamProxy(ctx, "removed", "private", &private, 0); err == nil {
		t.Fatal("late edit recreated settings for a retired account")
	}
}

func TestUpstreamProxyReadinessRecheckScope(t *testing.T) {
	ctx := context.Background()
	db, err := openStore(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	due := time.Now().Add(time.Hour)
	g := gateway{store: db, registry: &accountRegistry{probe: make(chan struct{}, 1), cache: map[string]readinessCache{}}}
	for _, id := range []string{"a", "b"} {
		g.registry.cache[id] = readinessCache{next: due}
		if _, err := db.db.Exec("INSERT INTO account_readiness(id) VALUES(?)", id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.saveUpstreamProxy(ctx, "b", "direct", nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := g.recheckProxyAccounts(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if !g.registry.cache["a"].next.IsZero() || g.registry.cache["b"].next != due {
		t.Fatal("global changes should prompt only inheriting accounts")
	}
	if err := g.recheckProxyAccounts(ctx, "b"); err != nil || !g.registry.cache["b"].next.IsZero() {
		t.Fatal("account did not receive its own recheck")
	}
}
