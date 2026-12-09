package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

type proxyInspector struct{ accountInspector }

func (proxyInspector) inspect(ctx context.Context) (accountInfo, error) {
	route, _ := ctx.Value(upstreamProxyKey{}).(string)
	workspace := map[string]string{"": "direct", "http://user:p%40ss@global.test:8080": "global", "socks5h://private.test:1080": "private"}[route]
	return accountInfo{Status: "ready", WorkspaceID: workspace}, nil
}

func TestPerRequestMCPProxyAndReadiness(t *testing.T) {
	newWorker := func(id string) remote {
		a := Account{ID: id, Home: t.TempDir()}
		e := newMCPEngine(a)
		srv := httptest.NewServer(newWorkerHandler(e, a, "test-token", &workerAccounts{provider: proxyInspector{}, auth: e.auth}))
		t.Cleanup(srv.Close)
		return remote{address: srv.URL, account: id, token: "test-token", client: workerClient()}
	}
	workers := []remote{newWorker("a"), newWorker("b")}
	routes := []struct{ url, workspace string }{
		{"http://user:p%40ss@global.test:8080", "global"},
		{"socks5h://private.test:1080", "private"},
		{"", "direct"},
	}
	// Both long-lived workers see different routes on overlapping requests.
	// Each switch must also bypass the eight-second account-readiness cache.
	for round := range len(routes) {
		var wg sync.WaitGroup
		for i, worker := range workers {
			route := routes[(round+i)%len(routes)]
			worker.proxyFor = func(context.Context, string) (string, error) { return route.url, nil }
			wg.Add(1)
			go func() {
				defer wg.Done()
				var info accountInfo
				err := worker.call(context.Background(), http.MethodGet, "/internal/account", nil, &info)
				if err != nil || info.WorkspaceID != route.workspace {
					t.Errorf("%s: got workspace %q, want %q, err %v", worker.account, info.WorkspaceID, route.workspace, err)
				}
			}()
		}
		wg.Wait()
	}
}
