//go:build linux

package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const poolFirstUID = 20000

// Leave Linux's nobody UID untouched. The active account limit is separate
// from this non-recycled UID range on rootless Docker user-namespace maps.
const poolLastOrdinal = 65533 - poolFirstUID + 1
const poolIdleTime = 5 * time.Minute

// The registry and sockets are accessible only to the supervisor. The homes
// directory is traversable but not listable. Children get no access to the
// registry, the supervisor's token or any other account's files.
type processPool struct {
	db                   *sql.DB
	lock                 *os.File
	root, runDir, exe    string
	token                [32]byte
	maxLive, maxAccounts int
	requests             chan struct{}
	mu                   sync.Mutex
	children             map[string]*poolChild
	authorizing          *poolChild
	closed               bool
	removing             map[int]*poolRemoval
	removeWG             sync.WaitGroup
}

type poolChild struct {
	id              string
	cmd             *exec.Cmd
	token, socket   string
	client          *http.Client
	transport       *http.Transport
	done            chan struct{}
	load            int
	last            time.Time
	stopping        bool
	loginGeneration uint64
}

func runPoolMode(ctx context.Context, mode string) error {
	if mode == "pool-child" {
		return servePoolChild(ctx, mcpWorkerHandler)
	}
	if os.Geteuid() != 0 {
		return errors.New("pool-worker must start as container root to assign distinct child UIDs")
	}
	root := env("POOL_DATA_DIR", "/var/lib/h2pool")
	token := os.Getenv("WORKER_POOL_TOKEN")
	if len(token) < 24 {
		return errors.New("set WORKER_POOL_TOKEN to a distinct secret of at least 24 characters")
	}
	maxAccounts, err := poolLimit("POOL_MAX_ACCOUNTS", 256, 4096)
	if err != nil {
		return err
	}
	maxLive, err := poolLimit("POOL_MAX_LIVE", 16, 128)
	if err != nil {
		return err
	}
	p, err := openProcessPool(root, token, maxAccounts, maxLive)
	if err != nil {
		return err
	}
	defer p.close()
	go p.sweep(ctx)
	return serve(ctx, p, env("LISTEN_ADDR", ":8081"))
}

func poolLimit(key string, defaultValue, maxValue int) (int, error) {
	value, err := strconv.Atoi(env(key, strconv.Itoa(defaultValue)))
	if err != nil || value < 1 || value > maxValue {
		return 0, fmt.Errorf("%s must be in [1,%d]", key, maxValue)
	}
	return value, nil
}

func openProcessPool(root, token string, maxAccounts, maxLive int) (p *processPool, err error) {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" {
		return nil, errors.New("POOL_DATA_DIR must be an absolute dedicated directory")
	}
	for _, dir := range []struct {
		path string
		mode os.FileMode
	}{{root, 0711}, {filepath.Join(root, "state"), 0700}, {filepath.Join(root, "homes"), 0711}} {
		if err = os.Mkdir(dir.path, dir.mode); err != nil && !os.IsExist(err) {
			return nil, err
		}
		st, e := os.Lstat(dir.path)
		if e != nil {
			return nil, e
		}
		if !st.IsDir() || st.Sys().(*syscall.Stat_t).Uid != 0 {
			return nil, errors.New("pool directories must be real root-owned directories")
		}
		if err = os.Chmod(dir.path, dir.mode); err != nil {
			return nil, err
		}
	}
	dir := filepath.Join(root, "state")
	lock, err := os.OpenFile(filepath.Join(dir, "supervisor.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			lock.Close()
		}
	}()
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return nil, errors.New("another supervisor owns this pool volume")
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "accounts.db"))
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			db.Close()
		}
	}()
	db.SetMaxOpenConns(1)
	_, err = db.Exec("CREATE TABLE IF NOT EXISTS accounts (ordinal INTEGER PRIMARY KEY, id TEXT NOT NULL UNIQUE)")
	if err != nil {
		return nil, err
	}
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS retired_accounts (
		id_hash BLOB PRIMARY KEY NOT NULL, ordinal INTEGER UNIQUE, pending INTEGER NOT NULL
	)`)
	if err != nil {
		return nil, err
	}
	// Reap any remaining account process before retiring its home and UID.
	if err = unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		return nil, err
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	runtimeDir, err := os.MkdirTemp("", "h2pool-")
	if err != nil {
		return nil, err
	}
	p = &processPool{db: db, lock: lock, root: root, runDir: runtimeDir, exe: exe, token: sha256.Sum256([]byte(token)), maxLive: maxLive, maxAccounts: maxAccounts, requests: make(chan struct{}, 128), children: map[string]*poolChild{}, removing: map[int]*poolRemoval{}}
	if err = p.resumeRemovals(); err != nil {
		os.Remove(runtimeDir)
		return nil, err
	}
	return p, nil
}

func (p *processPool) register(ctx context.Context, id string) error {
	// Never reuse or reassign an ordinal, even if the account is archived at
	// the gateway. That ordinal fixes its on-disk location and numeric UID.
	p.mu.Lock()
	defer p.mu.Unlock()
	hash := sha256.Sum256([]byte(id))
	var retired bool
	err := p.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM retired_accounts WHERE id_hash=?)", hash[:]).Scan(&retired)
	if err != nil {
		return err
	}
	if retired {
		return &UpstreamError{Status: 410, Message: "This account ID has been retired."}
	}
	_, err = p.db.ExecContext(ctx, `INSERT INTO accounts(ordinal,id)
		SELECT next,? FROM (SELECT MAX(last)+1 next FROM (
			SELECT COALESCE(MAX(ordinal),0) last FROM accounts
			UNION ALL SELECT COALESCE(MAX(ordinal),0) FROM retired_accounts))
		WHERE next<=? AND (SELECT COUNT(*) FROM accounts) < ?
		ON CONFLICT(id) DO NOTHING`, id, poolLastOrdinal, p.maxAccounts)
	if err != nil {
		return err
	}
	n, err := p.ordinal(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return &UpstreamError{Status: 409, Message: "The pool account limit is full."}
	}
	if err != nil {
		return err
	}
	return p.ensureHome(n)
}

func (p *processPool) ordinal(ctx context.Context, id string) (int, error) {
	var n int
	err := p.db.QueryRowContext(ctx, "SELECT ordinal FROM accounts WHERE id=?", id).Scan(&n)
	if err == nil && (n < 1 || n > poolLastOrdinal) {
		return 0, errors.New("invalid pool account ordinal")
	}
	return n, err
}

func (p *processPool) home(n int) string { return filepath.Join(p.root, "homes", strconv.Itoa(n)) }
func (p *processPool) ensureHome(n int) error {
	home := p.home(n)
	uid := poolFirstUID + n - 1
	// Root creates and assigns only the home itself. Nothing below a
	// child-owned directory is opened, traversed, or chowned by the supervisor.
	if err := os.Mkdir(home, 0700); err != nil && !os.IsExist(err) {
		return err
	}
	st, err := os.Lstat(home)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return errors.New("invalid pool home")
	}
	sys := st.Sys().(*syscall.Stat_t)
	if sys.Uid == 0 {
		if err := os.Chown(home, uid, uid); err != nil {
			return err
		}
	} else if int(sys.Uid) != uid || int(sys.Gid) != uid {
		return errors.New("unexpected pool home owner")
	}
	if st.Mode().Perm() != 0700 {
		return errors.New("pool home must have mode 0700")
	}
	return nil
}

func poolError(w http.ResponseWriter, err error) {
	var u *UpstreamError
	if !errors.As(err, &u) {
		u = &UpstreamError{Status: 503, Message: "The account supervisor is unavailable."}
	}
	writeJSON(w, u.Status, u)
}

func (p *processPool) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	sum := sha256.Sum256([]byte(bearer(r)))
	if subtle.ConstantTimeCompare(sum[:], p.token[:]) != 1 {
		http.Error(w, "unauthorized", 401)
		return
	}
	if r.URL.RawPath != "" {
		http.NotFound(w, r)
		return
	}
	raw, ok := strings.CutPrefix(r.URL.Path, "/accounts/")
	id, tail, nested := strings.Cut(raw, "/")
	if !ok || !identifier.MatchString(id) || r.Header.Get("X-Worker-ID") != id {
		http.NotFound(w, r)
		return
	}
	select {
	case p.requests <- struct{}{}:
		defer func() { <-p.requests }()
	default:
		poolError(w, &UpstreamError{Status: 503, Message: "The pool is busy."})
		return
	}
	if !nested && (r.Method == http.MethodPut || r.Method == http.MethodDelete) {
		change := p.register
		if r.Method == http.MethodDelete {
			change = p.remove
		}
		if err := change(r.Context(), id); err != nil {
			poolError(w, err)
			return
		}
		writeJSON(w, 200, struct{}{})
		return
	}
	path := "/" + tail
	if !nested || !poolRoute(r.Method, path) {
		http.NotFound(w, r)
		return
	}
	c, err := p.acquire(r.Context(), id)
	if err != nil {
		poolError(w, err)
		return
	}
	defer func() { p.mu.Lock(); c.load--; c.last = time.Now(); p.mu.Unlock() }()
	startLogin := r.Method == http.MethodPost && path == "/internal/account/login"
	isCallback := r.Method == http.MethodPost && path == "/internal/account/login/callback"
	p.mu.Lock()
	if p.children[id] != c || c.stopping {
		p.mu.Unlock()
		poolError(w, &UpstreamError{Status: 409, Message: "The account process is stopping."})
		return
	}
	if (startLogin && p.authorizing != nil) || (isCallback && p.authorizing != c) {
		p.mu.Unlock()
		poolError(w, &UpstreamError{Status: 409, Message: "Another authorization is active or this callback is no longer pending."})
		return
	}
	if startLogin {
		p.authorizing = c
		c.loginGeneration++
	}
	generation := c.loginGeneration
	p.mu.Unlock()
	proxy := httputil.ReverseProxy{Transport: c.transport, Rewrite: func(pr *httputil.ProxyRequest) {
		pr.Out.URL.Scheme = "http"
		pr.Out.URL.Host = "pool-child"
		pr.Out.URL.Path = path
		pr.Out.Host = "pool-child"
		pr.Out.Header.Set("Authorization", "Bearer "+c.token)
		pr.Out.Header.Set("X-Worker-ID", id)
	}, ModifyResponse: func(resp *http.Response) error {
		if r.Method == http.MethodDelete && path == "/internal/account/login" && resp.StatusCode == 200 {
			p.mu.Lock()
			if p.authorizing == c && c.loginGeneration == generation {
				p.authorizing = nil
			}
			p.mu.Unlock()
		}
		return nil
	}, ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
		poolError(w, &UpstreamError{Status: 502, Message: "The account process could not return a response.", Uncertain: submitsGeneration(r.Method, path)})
	}}
	if startLogin {
		defer func() { go p.watchLogin(c, generation) }()
	}
	proxy.ServeHTTP(w, r)
}

func poolRoute(method, path string) bool {
	switch method + " " + path {
	case "POST /internal/images", "POST /internal/jobs", "GET /internal/balance", "GET /internal/account", "GET /internal/account/login", "POST /internal/account/login", "DELETE /internal/account/login", "POST /internal/account/login/callback", "POST /internal/account/workspace":
		return true
	}
	id, ok := strings.CutPrefix(path, "/internal/jobs/")
	return method == "GET" && ok && upstreamJobID.MatchString(id)
}

func (p *processPool) acquire(ctx context.Context, id string) (*poolChild, error) {
	for {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, errors.New("pool closing")
		}
		// Recheck registration after every process-capacity wait, under the
		// same lock as retirement and launch. A pre-delete request can't
		// recreate the old home once the account has been fenced.
		n, err := p.ordinal(ctx, id)
		if err != nil {
			p.mu.Unlock()
			if errors.Is(err, sql.ErrNoRows) {
				return nil, &UpstreamError{Status: 404, Message: "Unregistered pool account."}
			}
			return nil, err
		}
		c := p.children[id]
		if c != nil && !c.stopping {
			if c.load >= 32 {
				p.mu.Unlock()
				return nil, &UpstreamError{Status: 503, Message: "The account process is busy."}
			}
			c.load++
			p.mu.Unlock()
			return c, nil
		}
		if c == nil && len(p.children) < p.maxLive {
			c, err := p.launchLocked(id, n)
			if err == nil {
				c.load++
			}
			p.mu.Unlock()
			return c, err
		}
		if c == nil {
			for _, v := range p.children {
				if v.load == 0 && p.authorizing != v && (c == nil || v.last.Before(c.last)) {
					c = v
				}
			}
			if c == nil {
				p.mu.Unlock()
				return nil, &UpstreamError{Status: 503, Message: "All pool processes are in use. Retry later."}
			}
			p.stopLocked(c)
		}
		done := c.done
		p.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-done:
		}
	}
}

func (p *processPool) launchLocked(id string, n int) (*poolChild, error) {
	if err := p.ensureHome(n); err != nil {
		return nil, err
	}
	home := p.home(n)
	socket := filepath.Join(p.runDir, strconv.Itoa(n)+".sock")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return nil, err
	}
	l.SetUnlinkOnClose(false)
	defer l.Close()
	cleanup := true
	defer func() {
		if cleanup {
			os.Remove(socket)
		}
	}()
	if err := os.Chmod(socket, 0600); err != nil {
		return nil, err
	}
	f, err := l.File()
	if err != nil {
		return nil, err
	}
	defer f.Close()
	uid := uint32(poolFirstUID + n - 1)
	c := &poolChild{id: id, token: rand.Text(), socket: socket, done: make(chan struct{}), last: time.Now()}
	cmd := exec.Command(p.exe, "pool-child")
	cmd.ExtraFiles = []*os.File{f}
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + home, "ACCOUNT_HOME=" + home, "H2_POOL_CHILD=1", "WORKER_ID=" + id, "WORKER_TOKEN=" + c.token}
	for _, name := range []string{"H2_MCP_CLIENT_ID", "H2_MCP_CLIENT_SECRET"} {
		if value := os.Getenv(name); value != "" {
			cmd.Env = append(cmd.Env, name+"="+value)
		}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL, Credential: &syscall.Credential{Uid: uid, Gid: uid, Groups: []uint32{}}}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	c.cmd = cmd
	c.transport = &http.Transport{MaxConnsPerHost: 32, MaxIdleConnsPerHost: 4, IdleConnTimeout: 30 * time.Second, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", socket)
	}}
	c.client = &http.Client{Transport: c.transport, Timeout: 3 * time.Second}
	p.children[id] = c
	cleanup = false
	go func() {
		var info unix.Siginfo
		var waitErr error
		for {
			waitErr = unix.Waitid(unix.P_PID, cmd.Process.Pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
			if waitErr != unix.EINTR {
				break
			}
		}
		p.mu.Lock()
		c.stopping = true
		// Keep the leader unreaped while signaling its group so its PID
		// cannot already have been reused by an unrelated account.
		if waitErr == nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		p.mu.Unlock()
		_ = cmd.Wait()
		for {
			_, e := syscall.Wait4(-cmd.Process.Pid, nil, 0, nil)
			if e != nil && e != syscall.EINTR {
				break
			}
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		c.transport.CloseIdleConnections()
		os.Remove(socket)
		delete(p.children, id)
		if p.authorizing == c {
			p.authorizing = nil
		}
		close(c.done)
	}()
	return c, nil
}

func (p *processPool) stopLocked(c *poolChild) {
	if !c.stopping {
		c.stopping = true
		_ = syscall.Kill(-c.cmd.Process.Pid, syscall.SIGKILL)
	}
}

func (p *processPool) sweep(ctx context.Context) {
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			_ = p.resumeRemovals()
			p.mu.Lock()
			for _, c := range p.children {
				if c.load == 0 && p.authorizing != c && time.Since(c.last) > poolIdleTime {
					p.stopLocked(c)
				}
			}
			p.mu.Unlock()
		}
	}
}

func (p *processPool) watchLogin(c *poolChild, generation uint64) {
	start := time.Now()
	for {
		p.mu.Lock()
		owns := p.authorizing == c && c.loginGeneration == generation
		p.mu.Unlock()
		if !owns {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		var info loginInfo
		r := remote{address: "http://pool-child", account: c.id, token: c.token, client: c.client}
		err := r.call(ctx, http.MethodGet, "/internal/account/login", nil, &info)
		cancel()
		if err == nil && !info.Active() {
			p.mu.Lock()
			if p.authorizing == c && c.loginGeneration == generation {
				p.authorizing = nil
			}
			p.mu.Unlock()
			return
		}
		if time.Since(start) > 12*time.Minute {
			p.mu.Lock()
			if p.authorizing == c && c.loginGeneration == generation && c.load == 0 {
				p.stopLocked(c)
			}
			p.mu.Unlock()
		}
		select {
		case <-c.done:
			return
		case <-time.After(time.Second):
		}
	}
}

func (p *processPool) close() {
	p.mu.Lock()
	p.closed = true
	var pending []<-chan struct{}
	for _, c := range p.children {
		pending = append(pending, c.done)
		p.stopLocked(c)
	}
	p.mu.Unlock()
	for _, done := range pending {
		<-done
	}
	p.removeWG.Wait()
	os.Remove(p.runDir)
	p.db.Close()
	p.lock.Close()
}

func servePoolChild(ctx context.Context, makeHandler func(Account, string) http.Handler) error {
	uid := os.Geteuid()
	if uid < poolFirstUID || uid >= poolFirstUID+poolLastOrdinal || uid != os.Getegid() || os.Getenv("H2_POOL_CHILD") != "1" {
		return errors.New("invalid pool-child identity")
	}
	syscall.Umask(0077)
	if os.Getenv("H2_POOL_PURGE") == "1" {
		return purgePoolHome()
	}
	a := Account{ID: os.Getenv("WORKER_ID"), Home: os.Getenv("ACCOUNT_HOME")}
	if !identifier.MatchString(a.ID) || !filepath.IsAbs(a.Home) || len(os.Getenv("WORKER_TOKEN")) < 24 {
		return errors.New("invalid pool-child configuration")
	}
	if err := os.Chdir(a.Home); err != nil {
		return err
	}
	temp := filepath.Join(a.Home, "tmp")
	if err := os.MkdirAll(temp, 0700); err != nil {
		return err
	}
	if err := os.Setenv("TMPDIR", temp); err != nil {
		return err
	}
	fd := os.NewFile(3, "pool-listener")
	if fd == nil {
		return errors.New("missing pool listener")
	}
	l, err := net.FileListener(fd)
	fd.Close()
	if err != nil {
		return err
	}
	defer l.Close()
	if l.Addr().Network() != "unix" {
		return errors.New("pool-child requires a Unix listener")
	}
	srv := http.Server{Handler: makeHandler(a, os.Getenv("WORKER_TOKEN")), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 75 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 64 << 10}
	go func() { <-ctx.Done(); srv.Close() }()
	err = srv.Serve(l)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
