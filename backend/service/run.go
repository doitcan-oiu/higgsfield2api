package service

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"higgsfield2api/backend/internal/workerlogin"
)

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func serve(ctx context.Context, h http.Handler, addr string) error {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, map[string]string{"status": "ok"}) })
	mux.Handle("/", h)
	srv := http.Server{Addr: addr, Handler: mux, BaseContext: func(net.Listener) context.Context { return ctx }, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 75 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 64 << 10}
	errs := make(chan error, 1)
	go func() { errs <- srv.ListenAndServe() }()
	log.Printf("listening on %s", addr)
	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 135*time.Second)
		defer cancel()
		return srv.Shutdown(shutdown)
	}
}

// Run starts a gateway or account worker, or checks service health.
func Run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	mode := "serve"
	if len(os.Args) > 1 {
		mode = os.Args[1]
	}
	switch mode {
	case "health":
		_, port, err := net.SplitHostPort(env("LISTEN_ADDR", ":8080"))
		if err != nil {
			return err
		}
		client := http.Client{Timeout: 2 * time.Second}
		r, err := client.Get("http://127.0.0.1:" + port + "/healthz")
		if err != nil {
			return err
		}
		r.Body.Close()
		if r.StatusCode != 200 {
			return errors.New("unhealthy service")
		}
		return nil
	case "serve":
		return runGateway(ctx)
	case "pool-worker", "pool-child":
		return runPoolMode(ctx, mode)
	case "worker":
		a := Account{ID: os.Getenv("WORKER_ID"), Home: env("ACCOUNT_HOME", "/var/lib/higgsfield")}
		if !identifier.MatchString(a.ID) {
			return errors.New("set WORKER_ID to the account label")
		}
		token := os.Getenv("WORKER_TOKEN")
		if len(token) < 24 {
			return errors.New("set WORKER_TOKEN to a private random secret")
		}
		return serve(ctx, mcpWorkerHandler(a, token), env("LISTEN_ADDR", ":8081"))
	default:
		return errors.New("usage: h2api serve | worker | pool-worker | health")
	}
}
func runGateway(parent context.Context) error {
	cfg, workers, projects, err := loadConfig(env("CONFIG_PATH", "config.json"))
	if err != nil {
		return err
	}
	db, err := openStore(env("DB_PATH", "data/jobs.db"))
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	if err = db.InitPolicy(ctx, cfg); err != nil {
		return err
	}
	if err = db.RecoverInterrupted(ctx); err != nil {
		return err
	}
	g := gateway{cfg: cfg, store: db, workers: workers, projects: projects, media: mediaClient()}
	if err = g.initRegistry(ctx, os.Getenv("H2_POOL_URL"), os.Getenv("H2_POOL_TOKEN")); err != nil {
		return err
	}
	handler := g.handler()
	var manager *accountManager
	if key := os.Getenv("H2_ADMIN_KEY"); key != "" {
		handler, manager, err = buildConsole(&g, key, env("ADMIN_ASSETS", "web/dist"))
		if err != nil {
			return err
		}
		defer manager.Close()
	}
	results := make(chan error, 2)
	if manager != nil {
		go func() {
			results <- serve(ctx, manager.Callback(), env("ADMIN_CALLBACK_ADDR", "127.0.0.1:"+workerlogin.CallbackPort))
		}()
	}
	done := make(chan struct{})
	go func() { defer close(done); g.poll(ctx) }()
	paymentsDone := make(chan struct{})
	go func() { defer close(paymentsDone); g.backfillPayments(ctx) }()
	go func() { results <- serve(ctx, handler, env("LISTEN_ADDR", ":8080")) }()
	err = <-results
	cancel()
	if manager != nil {
		err = errors.Join(err, <-results)
	}
	<-done
	<-paymentsDone
	return err
}
