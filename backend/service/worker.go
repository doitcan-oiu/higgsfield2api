package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"higgsfield2api/backend/internal/errtext"
)

const maxImage = 10 << 20

// Only the authenticated gateway supplies this metadata. It is forwarded to
// the selected child over the pool's Unix socket and never to the provider.
// Retain the internal wire header used by existing proxy configurations.
const upstreamProxyHeader = "X-H2-CLI-Proxy"

type upstreamProxyKey struct{}

func imageSuffix(b []byte) string {
	switch http.DetectContentType(b) {
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	}
	return ""
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	if exchange, ok := w.(*submissionWriter); ok {
		exchange.response = jsonResponseSnapshot(status, v)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func apiError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"type": code, "code": code, "message": errtext.Public(msg)}})
}
func bearer(r *http.Request) string {
	s := strings.Fields(r.Header.Get("Authorization"))
	if len(s) == 2 && strings.EqualFold(s[0], "Bearer") {
		return s[1]
	}
	return ""
}

type engine interface {
	Create(context.Context, Account, GenerateRequest) (string, error)
	Get(context.Context, Account, string) (JobState, error)
	Balance(context.Context, Account) (json.RawMessage, error)
}

func mcpWorkerHandler(a Account, token string) http.Handler {
	upstream := newMCPEngine(a)
	return newWorkerHandler(upstream, a, token, &workerAccounts{provider: upstream, auth: upstream.auth})
}

func newWorkerHandler(upstream engine, a Account, token string, accounts *workerAccounts) http.Handler {
	mux := http.NewServeMux()
	respond := func(w http.ResponseWriter, v any, err error) {
		if err != nil {
			var e *UpstreamError
			if !errors.As(err, &e) {
				e = &UpstreamError{Status: 502, Message: "The worker could not process the request."}
			}
			writeJSON(w, e.Status, e)
			return
		}
		writeJSON(w, 200, v)
	}
	if accounts != nil {
		accounts.routes(mux, respond)
	}
	generation := func(handle http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if accounts != nil {
				if !accounts.gate.TryRLock() {
					respond(w, nil, &UpstreamError{Status: 409, Message: "This account is being configured."})
					return
				}
				defer accounts.gate.RUnlock()
				if accounts.auth.status().Active() {
					respond(w, nil, &UpstreamError{Status: 409, Message: "Account authorization in progress."})
					return
				}
			}
			handle(w, r)
		}
	}
	mux.HandleFunc("POST /internal/images", generation(func(w http.ResponseWriter, r *http.Request) {
		var p imageWorkerInput
		if err := decodeNativeWorker(http.MaxBytesReader(w, r.Body, maxMediaRequest), &p); err != nil {
			respond(w, nil, &UpstreamError{Status: 400, Message: "Invalid worker payload."})
			return
		}
		img, ok := upstream.(interface {
			CreateImage(context.Context, Account, imageWorkerInput) (string, error)
		})
		if !ok {
			respond(w, nil, &UpstreamError{Status: 503, Message: "This worker does not support image generation."})
			return
		}
		id, err := img.CreateImage(r.Context(), a, p)
		respond(w, map[string]string{"id": id}, err)
	}))
	mux.HandleFunc("POST /internal/jobs", generation(func(w http.ResponseWriter, r *http.Request) {
		var p workerInput
		if err := decodeNativeWorker(http.MaxBytesReader(w, r.Body, maxMediaRequest), &p); err != nil {
			respond(w, nil, &UpstreamError{Status: 400, Message: "Invalid worker payload."})
			return
		}
		if err := p.validate(); err != nil {
			respond(w, nil, &UpstreamError{Status: 400, Message: err.Error()})
			return
		}
		if (p.DraftJobID != "" && p.DraftUpstreamID == "") || (p.DraftUpstreamID != "" && !upstreamJobID.MatchString(p.DraftUpstreamID)) {
			respond(w, nil, &UpstreamError{Status: 400, Message: "Draft reference was not resolved by the gateway."})
			return
		}
		req := GenerateRequest{Model: p.Model, Prompt: p.Prompt, Seconds: p.Seconds, Size: p.Size, TrialOnly: p.TrialOnly, TrialPlan: p.TrialPlan, UnlimitedOnly: p.UnlimitedOnly, ExpectedWorkspace: p.ExpectedWorkspace, Params: p.Params, Medias: p.Medias, DraftJobID: p.DraftUpstreamID}
		if len(p.Reference) > 0 {
			f, err := os.CreateTemp("", "higgs-ref-*"+imageSuffix(p.Reference))
			if err != nil {
				respond(w, nil, err)
				return
			}
			defer os.Remove(f.Name())
			_, err = f.Write(p.Reference)
			closeErr := f.Close()
			if err = errors.Join(err, closeErr); err != nil {
				respond(w, nil, err)
				return
			}
			req.ReferencePath = f.Name()
		}
		id, err := upstream.Create(r.Context(), a, req)
		respond(w, map[string]string{"id": id}, err)
	}))
	mux.HandleFunc("GET /internal/jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		state, err := upstream.Get(r.Context(), a, r.PathValue("id"))
		respond(w, state, err)
	})
	mux.HandleFunc("GET /internal/balance", func(w http.ResponseWriter, r *http.Request) {
		bal, err := upstream.Balance(r.Context(), a)
		respond(w, bal, err)
	})
	mux.HandleFunc("GET /internal/models", func(w http.ResponseWriter, r *http.Request) {
		unlimited := r.URL.Query().Get("unlim") == "true"
		if !r.URL.Query().Has("unlim") {
			if scope, ok := upstream.(interface {
				modelCatalogUnlimited(context.Context) (bool, error)
			}); ok {
				var err error
				unlimited, err = scope.modelCatalogUnlimited(r.Context())
				if err != nil {
					respond(w, nil, err)
					return
				}
			}
		}
		if provider, ok := upstream.(interface {
			modelCatalog(context.Context, bool) (modelCatalog, error)
		}); ok {
			catalog, err := provider.modelCatalog(r.Context(), unlimited)
			respond(w, catalog, err)
			return
		}
		respond(w, legacyModelCatalog(unlimited), nil)
	})
	want := sha256.Sum256([]byte(token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := sha256.Sum256([]byte(bearer(r)))
		if subtle.ConstantTimeCompare(want[:], got[:]) != 1 || r.Header.Get("X-Worker-ID") != a.ID {
			http.Error(w, "unauthorized", 401)
			return
		}
		var proxyURL string // An absent header selects a direct upstream connection.
		if values := r.Header.Values(upstreamProxyHeader); len(values) > 0 {
			raw, err := base64.RawStdEncoding.DecodeString(values[0])
			if len(values) != 1 || err != nil {
				http.Error(w, "invalid upstream proxy configuration", http.StatusBadRequest)
				return
			}
			u, err := parseUpstreamProxy(string(raw))
			if err != nil {
				http.Error(w, "invalid upstream proxy configuration", http.StatusBadRequest)
				return
			}
			proxyURL = u.String()
		}
		mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), upstreamProxyKey{}, proxyURL)))
	})
}

type remote struct {
	address, token, account string
	client                  *http.Client
	proxyFor                func(context.Context, string) (string, error)
}

// Gateway-to-worker traffic (including internal credentials) stays off both
// the account's proxy and any HTTP_PROXY inherited by the gateway's process.
var workerTransport = func() *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	return tr
}()

func workerClient() *http.Client {
	return &http.Client{Transport: workerTransport, Timeout: 125 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func submitsGeneration(method, path string) bool {
	return method == http.MethodPost && (path == "/internal/jobs" || path == "/internal/images")
}

func (c remote) call(ctx context.Context, method, path string, payload any, dest any) error {
	maySubmit := submitsGeneration(method, path)
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.address+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("X-Worker-ID", c.account)
	// Status/cancel/callback address an authorization flow already started with its
	// original proxy. They must remain usable during a configuration change.
	loginControl := path == "/internal/account/login/callback" || (path == "/internal/account/login" && method != http.MethodPost)
	if c.proxyFor != nil && !loginControl {
		proxyURL, err := c.proxyFor(ctx, c.account)
		if err != nil {
			return &UpstreamError{Status: 503, Message: "Could not load this account's MCP proxy configuration."}
		}
		if proxyURL != "" {
			req.Header.Set(upstreamProxyHeader, base64.RawStdEncoding.EncodeToString([]byte(proxyURL)))
		}
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return &UpstreamError{Status: 502, Message: "Account worker is unreachable.", Uncertain: maySubmit}
	}
	defer resp.Body.Close()
	responseLimit := 2 << 20
	if isModelCatalogPath(path) {
		responseLimit = maxModelCatalogBytes
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(responseLimit)+1))
	if err != nil || len(data) > responseLimit {
		return &UpstreamError{Status: 502, Message: "Incomplete account worker response.", Uncertain: maySubmit}
	}
	if resp.StatusCode != 200 {
		if isModelCatalogPath(path) && (resp.StatusCode == 404 || resp.StatusCode == 405 || resp.StatusCode == 501) {
			return &UpstreamError{Status: resp.StatusCode, Message: "Account worker has no model catalog route."}
		}
		var e UpstreamError
		if json.Unmarshal(data, &e) == nil && e.Status == resp.StatusCode && e.Status >= 400 && e.Status <= 599 && e.Message != "" {
			return &e
		}
		return &UpstreamError{Status: 502, Message: "Account worker rejected the request.", Uncertain: maySubmit}
	}
	if err = json.Unmarshal(data, dest); err != nil {
		return &UpstreamError{Status: 502, Message: "Invalid account worker response.", Uncertain: maySubmit}
	}
	return nil
}
func (c remote) status(ctx context.Context, id string) (JobState, error) {
	var v JobState
	err := c.call(ctx, "GET", "/internal/jobs/"+url.PathEscape(id), nil, &v)
	return v, err
}
