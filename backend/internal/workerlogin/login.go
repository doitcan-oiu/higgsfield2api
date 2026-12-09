// Package workerlogin defines the worker/gateway contract for browser OAuth.
package workerlogin

import (
	"errors"
	"net/url"
	"strings"
	"time"
)

const CallbackPort = "8766"
const CallbackHost = "localhost:" + CallbackPort
const CallbackURL = "http://" + CallbackHost + "/callback"

// CIMD uses the same IP-literal loopback callback as the desktop client while
// retaining the gateway's existing port and legacy registered callback.
const LoopbackCallbackURL = "http://127.0.0.1:" + CallbackPort + "/callback"
const Lifetime = 10 * time.Minute

func ValidCallbackHost(host string) bool {
	return host == CallbackHost || host == "127.0.0.1:"+CallbackPort
}

type Info struct {
	Status       string `json:"status"`
	AuthorizeURL string `json:"authorize_url,omitempty"`
	ExpiresAt    int64  `json:"expires_at,omitempty"`
	Message      string `json:"message,omitempty"`
}

func (i Info) Active() bool {
	return i.Status == "starting" || i.Status == "awaiting_authorization" || i.Status == "processing" || i.Status == "canceling"
}

var ErrBusy = errors.New("a login is already in progress")
var ErrState = errors.New("this login is no longer pending")

func AuthorizationState(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Fragment != "" {
		return "", errors.New("unexpected MCP authorization endpoint")
	}
	clerk := u.Host == "higgsfield.ai" && u.EscapedPath() == "/_clerk/oauth/authorize"
	if !clerk && (u.Host != "mcp.higgsfield.ai" || u.EscapedPath() != "/oauth2/authorize") {
		return "", errors.New("unexpected MCP authorization endpoint")
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", errors.New("invalid MCP authorization query")
	}
	required := []string{"state", "redirect_uri", "code_challenge", "code_challenge_method", "response_type", "client_id"}
	if clerk {
		required = append(required, "resource")
	} else {
		required = append(required, "prompt", "max_age")
	}
	for _, name := range required {
		if len(q[name]) != 1 || q.Get(name) == "" {
			return "", errors.New("invalid MCP authorization parameters")
		}
	}
	if values, present := q["resource"]; present && (len(values) != 1 || values[0] != "https://mcp.higgsfield.ai/mcp") {
		return "", errors.New("invalid MCP authorization resource")
	}
	if !clerk && (q.Get("prompt") != "login" || q.Get("max_age") != "0") {
		return "", errors.New("invalid MCP authorization parameters")
	}
	state := q.Get("state")
	callback := q.Get("redirect_uri")
	if q.Get("response_type") != "code" || (callback != CallbackURL && callback != LoopbackCallbackURL) || q.Get("code_challenge_method") != "S256" || len(state) < 12 || len(state) > 512 || strings.ContainsAny(state, "\r\n\x00") {
		return "", errors.New("invalid MCP authorization parameters")
	}
	return state, nil
}

type Reply struct {
	State string `json:"state"`
	Code  string `json:"code,omitempty"`
	Error string `json:"error,omitempty"`
}

func (r Reply) Valid() bool {
	return len(r.State) >= 12 && len(r.State) <= 512 && (r.Code != "") != (r.Error != "") && len(r.Code) <= 4096 && len(r.Error) <= 256 &&
		!strings.ContainsAny(r.State+r.Code+r.Error, "\r\n\x00")
}
