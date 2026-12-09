package service

import (
	"context"
	"crypto/sha256"
	"net/http"
	"sync"
	"time"

	"higgsfield2api/backend/internal/workerlogin"
)

type loginInfo = workerlogin.Info

type workspaceInfo struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type accountInfo struct {
	subscriptionTrial
	MCPUnlimAvailable   *bool               `json:"mcp_unlim_available,omitempty"`
	MCPUnlimModels      []string            `json:"mcp_unlim_models"` // nil if the server has no per-model catalog.
	MCPUnlimModelNames  map[string]string   `json:"mcp_unlim_model_names,omitempty"`
	MCPUnlimAudioModels []catalogModelLabel `json:"mcp_unlim_audio_models,omitempty"`
	MCPTrial            bool                `json:"mcp_trial,omitempty"`
	MCPTrialOnly        bool                `json:"mcp_trial_only,omitempty"` // A known trial losing its last free use does not establish a paid subscription.
	TrialExpiresAt      int64               `json:"trial_expires_at,omitempty"`
	Status              string              `json:"status"`
	Configured          bool                `json:"configured,omitempty"`
	Email               string              `json:"email,omitempty"`
	Name                string              `json:"name,omitempty"`
	Plan                string              `json:"plan,omitempty"`
	Credits             *float64            `json:"credits,omitempty"`
	WorkspaceID         string              `json:"workspace_id,omitempty"`
	Workspaces          []workspaceInfo     `json:"workspaces"`
}

type catalogModelLabel struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// Audio models are informational in the console. Read them only when opening
// account details so audio discovery cannot affect image/video billing or readiness.
func (m *mcpEngine) unlimitedAudioModels(ctx context.Context) ([]catalogModelLabel, error) {
	tools, err := m.rpc.tools(ctx)
	if err != nil {
		return nil, err
	}
	tool := catalogListTool(tools, "models_list", "models_explore")
	if tool == "" {
		return nil, nil
	}
	audio, err := m.mediaAllowance(ctx, tool, "audio")
	if err != nil {
		return nil, err
	}
	var labels []catalogModelLabel
	for _, id := range audio.models {
		labels = append(labels, catalogModelLabel{ID: id, Name: audio.names[id]})
	}
	return labels, nil
}

type accountInspector interface {
	inspect(context.Context) (accountInfo, error)
	setWorkspace(context.Context, string) error
}

type accountLogin interface {
	start(context.Context) (loginInfo, error)
	status() loginInfo
	cancel()
	complete(context.Context, workerlogin.Reply) error
}

type workerAccounts struct {
	provider    accountInspector
	auth        accountLogin
	gate        sync.RWMutex
	cacheMu     sync.Mutex
	cached      accountInfo
	cachedProxy [32]byte
	cacheUntil  time.Time
}

func (w *workerAccounts) invalidate() {
	w.cacheMu.Lock()
	w.cacheUntil = time.Time{}
	w.cacheMu.Unlock()
}

func (w *workerAccounts) inspect(ctx context.Context) (accountInfo, error) {
	// Coalesce UI requests so refreshing a page reuses recent MCP results.
	w.cacheMu.Lock()
	defer w.cacheMu.Unlock()
	proxyURL, _ := ctx.Value(upstreamProxyKey{}).(string)
	proxyHash := sha256.Sum256([]byte(proxyURL))
	if w.cachedProxy == proxyHash && time.Now().Before(w.cacheUntil) {
		return w.cached, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	info, err := w.provider.inspect(ctx)
	if err == nil {
		w.cached = info
		w.cachedProxy = proxyHash
		w.cacheUntil = time.Now().Add(8 * time.Second)
	}
	return info, err
}

func (w *workerAccounts) routes(mux *http.ServeMux, respond func(http.ResponseWriter, any, error)) {
	busy := &UpstreamError{Status: 409, Message: "The account is busy with generation or another account change."}
	mux.HandleFunc("GET /internal/account", func(rw http.ResponseWriter, r *http.Request) {
		withAudio := r.URL.Query().Get("include") == "audio_models"
		if withAudio {
			w.gate.RLock()
			defer w.gate.RUnlock()
		}
		info, err := w.inspect(r.Context())
		if withAudio && err == nil && info.Status == "ready" && info.WorkspaceID != "" {
			if catalog, ok := w.provider.(interface {
				unlimitedAudioModels(context.Context) ([]catalogModelLabel, error)
			}); ok {
				ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
				defer cancel()
				// Older servers can reject type=audio while account inspection succeeds.
				info.MCPUnlimAudioModels, _ = catalog.unlimitedAudioModels(ctx)
			}
		}
		respond(rw, info, err)
	})
	mux.HandleFunc("POST /internal/account/workspace", func(rw http.ResponseWriter, r *http.Request) {
		var p struct {
			ID string `json:"id"`
		}
		if decodeJSON(http.MaxBytesReader(rw, r.Body, 1024), &p) != nil {
			respond(rw, nil, &UpstreamError{Status: 400, Message: "Invalid workspace request."})
			return
		}
		if !w.gate.TryLock() {
			respond(rw, nil, busy)
			return
		}
		defer w.gate.Unlock()
		ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		defer cancel()
		if w.auth.status().Active() {
			respond(rw, nil, busy)
			return
		}
		err := w.provider.setWorkspace(ctx, p.ID)
		w.invalidate()
		respond(rw, struct{}{}, err)
	})
	mux.HandleFunc("GET /internal/account/login", func(rw http.ResponseWriter, r *http.Request) {
		respond(rw, w.auth.status(), nil)
	})
	mux.HandleFunc("DELETE /internal/account/login", func(rw http.ResponseWriter, r *http.Request) {
		w.auth.cancel()
		respond(rw, struct{}{}, nil)
	})
	mux.HandleFunc("POST /internal/account/login", func(rw http.ResponseWriter, r *http.Request) {
		if !w.gate.TryLock() {
			respond(rw, nil, busy)
			return
		}
		defer w.gate.Unlock()
		info, err := w.auth.start(r.Context())
		respond(rw, info, err)
	})
	mux.HandleFunc("POST /internal/account/login/callback", func(rw http.ResponseWriter, r *http.Request) {
		var reply workerlogin.Reply
		if decodeJSON(http.MaxBytesReader(rw, r.Body, 8192), &reply) != nil || !reply.Valid() {
			respond(rw, nil, &UpstreamError{Status: 400, Message: "Invalid login callback."})
			return
		}
		w.gate.Lock()
		defer w.gate.Unlock()
		err := w.auth.complete(r.Context(), reply)
		w.invalidate()
		respond(rw, struct{}{}, err)
	})
}
