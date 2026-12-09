// Streamable HTTP transport for the official Higgsfield MCP resource.
package service

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const mcpResource = "https://mcp.higgsfield.ai/mcp"

// Client identity and headers match the working Electron client.
const mcpClientName = "claude"
const mcpClientVersion = "1.0"
const mcpProtocol = "2024-11-05"
const mcpUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/147.0.0.0 Safari/537.36"
const mcpBodyLimit = 8 << 20

type mcpProxyRoute struct{}

var mcpTransport = func() *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	// The reference HttpClient does not advertise automatic decompression.
	tr.DisableCompression = true
	tr.Proxy = func(req *http.Request) (*url.URL, error) {
		proxy, _ := req.Context().Value(mcpProxyRoute{}).(*url.URL)
		return proxy, nil
	}
	tr.MaxResponseHeaderBytes = 64 << 10
	tr.ResponseHeaderTimeout = 90 * time.Second
	return tr
}()

type routedMCPTransport struct{ proxy *url.URL }

func (t routedMCPTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return mcpTransport.RoundTrip(req.WithContext(context.WithValue(req.Context(), mcpProxyRoute{}, t.proxy)))
}

// Proxy choice is captured per client. net/http keeps different proxy URLs
// (including their userinfo) in separate connection pools.
func mcpHTTPClient(ctx context.Context) (*http.Client, error) {
	var route routedMCPTransport
	if raw, _ := ctx.Value(upstreamProxyKey{}).(string); raw != "" {
		u, err := parseUpstreamProxy(raw)
		if err != nil {
			return nil, err
		}
		route.proxy = u
	}
	return &http.Client{Transport: route, Timeout: 110 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, nil
}

type mcpTool struct {
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	InputSchema  json.RawMessage `json:"inputSchema"`
	OutputSchema json.RawMessage `json:"outputSchema"`
}

type mcpContent struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	MIMEType string `json:"mimeType"`
	URI      string `json:"uri"`
	Data     string `json:"data"`
}

type mcpResult struct {
	Content           []mcpContent    `json:"content"`
	StructuredContent json.RawMessage `json:"structuredContent"`
	IsError           bool            `json:"isError"`
}

type mcpSession struct {
	key      [32]byte
	catalog  []mcpTool
	listedAt time.Time
	idMu     sync.RWMutex
	id       string
}

func (s *mcpSession) sessionID() string {
	s.idMu.RLock()
	defer s.idMu.RUnlock()
	return s.id
}

func (s *mcpSession) updateID(sent string, headers http.Header) error {
	values := headers.Values("Mcp-Session-Id")
	if len(values) == 0 {
		return nil
	}
	if len(values) != 1 || len(values[0]) == 0 || len(values[0]) > 1024 {
		return errMCPResponse
	}
	for _, b := range []byte(values[0]) {
		if b < 0x21 || b > 0x7e {
			return errMCPResponse
		}
	}
	s.idMu.Lock()
	defer s.idMu.Unlock()
	// An older concurrent response must not replace a newer session ID.
	// Each authorization/route owns this object, including while requests finish.
	if s.id == sent {
		s.id = values[0]
	}
	return nil
}

type mcpRPC struct {
	endpoint   string
	token      func(context.Context) (string, error)
	invalidate func(string)
	nextID     atomic.Uint64
	mu         sync.Mutex // protects initialization and session replacement
	session    *mcpSession
	listMu     sync.Mutex // coalesces catalog refreshes for this account
}

func newMCPRPC(token func(context.Context) (string, error)) *mcpRPC {
	return &mcpRPC{endpoint: mcpResource, token: token}
}

type mcpRequest struct {
	Version string `json:"jsonrpc"`
	ID      uint64 `json:"id,omitempty"` // zero is reserved for notifications
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type mcpResponse struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code int `json:"code"`
	} `json:"error"`
}

var errMCPResponse = errors.New("invalid MCP response")
var errMCPSessionLost = errors.New("MCP session expired")

func mcpFailure(status int, message string, uncertain bool) error {
	return &UpstreamError{Status: status, Message: message, Uncertain: uncertain}
}

func (c *mcpRPC) connect(ctx context.Context) (*mcpSession, string, error) {
	token, err := c.token(ctx)
	if err != nil {
		return nil, "", err
	}
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return nil, "", mcpFailure(401, "MCP account authorization is required.", false)
	}
	route, _ := ctx.Value(upstreamProxyKey{}).(string)
	key := sha256.Sum256([]byte(token + "\x00" + route))
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.session != nil && c.session.key == key {
		return c.session, token, nil
	}
	s := &mcpSession{key: key}
	var initialized json.RawMessage
	params := map[string]any{"protocolVersion": mcpProtocol, "capabilities": struct{}{},
		"clientInfo": map[string]string{"name": mcpClientName, "version": mcpClientVersion}}
	_, err = c.post(ctx, token, s, "initialize", params, &initialized, false)
	if err != nil {
		return nil, token, err
	}
	// Publish the session only after the complete handshake. Concurrent requests
	// must not submit a tool before the server has received initialized.
	if _, err = c.post(ctx, token, s, "notifications/initialized", map[string]any{}, nil, false); err != nil {
		return nil, token, err
	}
	c.session = s
	return s, token, nil
}

// A handshake or read can be repeated once with fresh authorization or session.
// Never replay a mutation once its request has been dispatched.
func (c *mcpRPC) invoke(ctx context.Context, write bool, fn func(*mcpSession, string) error) error {
	for attempt := 0; attempt < 2; attempt++ {
		s, token, err := c.connect(ctx)
		called := err == nil
		if called {
			err = fn(s, token)
		}
		if errors.Is(err, errMCPSessionLost) {
			c.mu.Lock()
			if c.session == s {
				c.session = nil
			}
			c.mu.Unlock()
			if attempt == 0 && !(called && write) {
				continue
			}
		}
		var authErr *UpstreamError
		if c.invalidate != nil && token != "" && errors.As(err, &authErr) && authErr.Status == http.StatusUnauthorized {
			c.invalidate(token)
			if attempt == 0 && !(called && write) {
				continue
			}
		}
		return err
	}
	return mcpFailure(401, "Higgsfield MCP requires a fresh authorization.", false)
}

func (c *mcpRPC) tools(ctx context.Context) ([]mcpTool, error) {
	c.listMu.Lock()
	defer c.listMu.Unlock()
	var catalog []mcpTool
	err := c.invoke(ctx, false, func(s *mcpSession, token string) error {
		if time.Since(s.listedAt) < time.Minute {
			catalog = s.catalog
			return nil
		}
		tools := make([]mcpTool, 0)
		seenNames, seenCursors := make(map[string]bool), make(map[string]bool)
		cursor := ""
		catalogBytes := 0
		for page := 0; page < 64; page++ {
			params := map[string]string{}
			if cursor != "" {
				params["cursor"] = cursor
			}
			var result struct {
				Tools      []mcpTool `json:"tools"`
				NextCursor string    `json:"nextCursor"`
			}
			if _, err := c.post(ctx, token, s, "tools/list", params, &result, false); err != nil {
				return err
			}
			if result.Tools == nil || len(tools)+len(result.Tools) > 4096 {
				break
			}
			for _, t := range result.Tools {
				catalogBytes += len(t.Name) + len(t.Description) + len(t.InputSchema) + len(t.OutputSchema)
				if catalogBytes > 2*mcpBodyLimit || t.Name == "" || seenNames[t.Name] || len(t.InputSchema) == 0 || t.InputSchema[0] != '{' {
					return mcpFailure(502, "Higgsfield MCP sent an invalid tool definition.", false)
				}
				seenNames[t.Name] = true
				tools = append(tools, t)
			}
			cursor = result.NextCursor
			if cursor == "" {
				s.catalog, s.listedAt = tools, time.Now()
				catalog = tools
				return nil
			}
			if seenCursors[cursor] || len(cursor) > 8192 {
				break
			}
			seenCursors[cursor] = true
		}
		return mcpFailure(502, "Higgsfield MCP returned an invalid tool catalog.", false)
	})
	return catalog, err
}

func (c *mcpRPC) call(ctx context.Context, name string, args map[string]any, maySubmit bool) (mcpResult, error) {
	var result mcpResult
	if args == nil {
		args = map[string]any{}
	}
	err := c.invoke(ctx, maySubmit, func(s *mcpSession, token string) error {
		_, err := c.post(ctx, token, s, "tools/call", map[string]any{"name": name, "arguments": args}, &result, maySubmit)
		if err == nil && result.Content == nil && len(result.StructuredContent) == 0 {
			return mcpFailure(502, "Higgsfield MCP returned an incomplete tool result.", maySubmit)
		}
		return err
	})
	return result, err
}

func (c *mcpRPC) post(ctx context.Context, token string, session *mcpSession, method string, params, out any, maySubmit bool) (http.Header, error) {
	var id uint64
	if out != nil {
		id = c.nextID.Add(1)
	}
	payload, err := json.Marshal(mcpRequest{Version: "2.0", ID: id, Method: method, Params: params})
	if err != nil {
		return nil, mcpFailure(400, "Invalid MCP request arguments.", false)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, mcpFailure(500, "Invalid MCP endpoint.", false)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("User-Agent", mcpUserAgent)
	sessionID := session.sessionID()
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
	client, err := mcpHTTPClient(ctx)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, mcpFailure(502, "Could not reach Higgsfield MCP.", maySubmit)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == http.StatusNotFound && sessionID != "" {
			return nil, errors.Join(errMCPSessionLost,
				mcpFailure(502, "Higgsfield MCP rejected an expired session.", maySubmit))
		}
		switch resp.StatusCode {
		case 401:
			return nil, mcpFailure(401, "Higgsfield MCP requires a fresh authorization.", false)
		case 403:
			return nil, mcpFailure(403, "Higgsfield MCP denied this account's request.", false)
		case 402:
			return nil, mcpFailure(402, "Higgsfield MCP requires an eligible trial or sufficient credits.", false)
		case 429:
			return nil, mcpFailure(429, "Higgsfield MCP rate-limited the account.", false)
		default:
			return nil, mcpFailure(502, "Higgsfield MCP rejected the HTTP request.", maySubmit)
		}
	}
	if id == 0 {
		if err := session.updateID(sessionID, resp.Header); err != nil {
			return nil, mcpFailure(502, "Higgsfield MCP returned an invalid session identifier.", maySubmit)
		}
		return resp.Header, nil
	}
	kind, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	var reply mcpResponse
	if err == nil {
		switch kind {
		case "application/json":
			var body []byte
			body, err = io.ReadAll(io.LimitReader(resp.Body, mcpBodyLimit+1))
			if err == nil && len(body) <= mcpBodyLimit {
				err = json.Unmarshal(body, &reply)
			}
		case "text/event-stream":
			reply, err = readMCPStream(resp.Body, id)
		default:
			err = errMCPResponse
		}
	}
	if err != nil || reply.Version != "2.0" || string(reply.ID) != strconv.FormatUint(id, 10) ||
		reply.Method != "" || (reply.Error != nil) == (len(reply.Result) != 0) {
		return nil, mcpFailure(502, "Higgsfield MCP returned an invalid or incomplete response.", maySubmit)
	}
	if reply.Error != nil {
		if reply.Error.Code == -32601 || reply.Error.Code == -32602 {
			return nil, mcpFailure(422, "Higgsfield MCP does not support the requested tool or parameters.", false)
		}
		return nil, mcpFailure(502, "Higgsfield MCP could not complete the RPC request.", maySubmit)
	}
	if len(reply.Result) == 0 || reply.Result[0] != '{' || json.Unmarshal(reply.Result, out) != nil {
		return nil, mcpFailure(502, "Higgsfield MCP returned an unreadable RPC result.", maySubmit)
	}
	if err := session.updateID(sessionID, resp.Header); err != nil {
		return nil, mcpFailure(502, "Higgsfield MCP returned an invalid session identifier.", maySubmit)
	}
	return resp.Header, nil
}

// Return as soon as the response to this POST arrives. An SSE connection can
// stay open after the result, and progress notifications can precede it.
func readMCPStream(r io.Reader, id uint64) (mcpResponse, error) {
	scan := bufio.NewScanner(io.LimitReader(r, mcpBodyLimit+1))
	scan.Buffer(make([]byte, 4096), mcpBodyLimit)
	var event string
	var data bytes.Buffer
	for scan.Scan() {
		line := scan.Text()
		switch {
		case line == "":
			if data.Len() != 0 && (event == "" || event == "message") {
				var msg mcpResponse
				if json.Unmarshal(data.Bytes(), &msg) != nil || msg.Version != "2.0" {
					return mcpResponse{}, errMCPResponse
				}
				if msg.Method == "" && string(msg.ID) == strconv.FormatUint(id, 10) {
					return msg, nil
				}
			}
			data.Reset()
			event = ""
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimPrefix(line[6:], " ")
		case strings.HasPrefix(line, "data:"):
			data.WriteString(strings.TrimPrefix(line[5:], " "))
			data.WriteByte('\n')
		}
	}
	return mcpResponse{}, errMCPResponse
}
