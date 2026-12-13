package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"
)

type Config struct {
	Socket     string
	Workspace  int64
	Role       int64
	Generation int64
}

func FromEnv() (Config, error) {
	var config Config
	config.Socket = os.Getenv("AGT_HUB_SOCKET")
	if config.Socket == "" {
		return config, fmt.Errorf("AGT_HUB_SOCKET is required")
	}
	for key, dst := range map[string]*int64{"AGT_WORKSPACE_ID": &config.Workspace, "AGT_ROLE_ID": &config.Role, "AGT_GENERATION": &config.Generation} {
		value, err := strconv.ParseInt(os.Getenv(key), 10, 64)
		if err != nil || value < 1 {
			return Config{}, fmt.Errorf("%s must be a positive integer", key)
		}
		*dst = value
	}
	return config, nil
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}
type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type server struct {
	config  Config
	http    *http.Client
	stream  *http.Client
	version string
	known   bool
}

type catalog struct {
	Version string          `json:"version"`
	Tools   json.RawMessage `json:"tools"`
}

func newServer(config Config) (server, func()) {
	dialer := net.Dialer{}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, "unix", config.Socket)
	}}
	redirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return server{config: config, http: &http.Client{Transport: transport, Timeout: 15 * time.Second, CheckRedirect: redirect}, stream: &http.Client{Transport: transport, CheckRedirect: redirect}}, transport.CloseIdleConnections
}

func (s *server) catalog(ctx context.Context) (catalog, error) {
	status, data, err := s.request(ctx, http.MethodGet, fmt.Sprintf("/v1/workspaces/%d/mcp/tools?role_id=%d&generation=%d", s.config.Workspace, s.config.Role, s.config.Generation), nil)
	if err != nil {
		return catalog{}, err
	}
	if status >= 300 {
		return catalog{}, fmt.Errorf("hub HTTP %d: %s", status, errorMessage(data))
	}
	var value catalog
	if err := json.Unmarshal(data, &value); err != nil {
		return value, err
	}
	if value.Version == "" || len(value.Tools) == 0 {
		return value, fmt.Errorf("invalid Hub tools catalog")
	}
	return value, nil
}

func (s *server) handle(ctx context.Context, raw []byte) (response, bool) {
	r := response{JSONRPC: "2.0", ID: json.RawMessage("null")}
	var in request
	if !json.Valid(raw) {
		r.Error = &rpcError{-32700, "parse error"}
		return r, true
	}
	if err := json.Unmarshal(raw, &in); err != nil || in.JSONRPC != "2.0" || in.Method == "" {
		r.Error = &rpcError{-32600, "invalid request"}
		return r, true
	}
	if in.ID == nil {
		return r, false
	}
	var id any
	if err := json.Unmarshal(in.ID, &id); err != nil {
		r.Error = &rpcError{-32600, "invalid request ID"}
		return r, true
	}
	switch id.(type) {
	case string, float64, nil:
	default:
		r.Error = &rpcError{-32600, "invalid request ID"}
		return r, true
	}
	r.ID = in.ID
	switch in.Method {
	case "initialize":
		var init struct {
			Version string `json:"protocolVersion"`
		}
		if err := json.Unmarshal(in.Params, &init); err != nil || init.Version == "" {
			r.Error = &rpcError{-32602, "invalid initialize params"}
			break
		}
		switch init.Version {
		case "2024-11-05", "2025-03-26", "2025-06-18":
		default:
			init.Version = "2025-06-18"
		}
		r.Result = map[string]any{"protocolVersion": init.Version, "capabilities": map[string]any{"tools": map[string]bool{"listChanged": true}}, "serverInfo": map[string]string{"name": "agt-mcp", "version": "0.1.0"}}
	case "ping":
		r.Result = map[string]any{}
	case "tools/list":
		if s.config.Socket == "" {
			r.Result = map[string]any{"tools": []json.RawMessage{}}
			break
		}
		value, err := s.catalog(ctx)
		if err != nil {
			r.Error = &rpcError{-32603, err.Error()}
			break
		}
		s.version, s.known = value.Version, true
		r.Result = map[string]any{"tools": value.Tools}
	case "tools/call":
		if s.config.Socket == "" {
			r.Error = &rpcError{-32601, "no tools registered"}
			break
		}
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(in.Params, &params); err != nil || params.Name == "" {
			r.Error = &rpcError{-32602, "invalid tool params"}
			break
		}
		r.Result = s.call(ctx, params.Name, params.Arguments)
	default:
		r.Error = &rpcError{-32601, "method not found"}
	}
	return r, true
}

func (s *server) call(ctx context.Context, name string, arguments json.RawMessage) json.RawMessage {
	status, data, err := s.request(ctx, http.MethodPost, fmt.Sprintf("/v1/workspaces/%d/mcp/call", s.config.Workspace), map[string]any{"role_id": s.config.Role, "generation": s.config.Generation, "name": name, "arguments": arguments})
	if err != nil {
		return callError(502, err.Error())
	}
	if status >= 300 {
		return callError(status, errorMessage(data))
	}
	if !json.Valid(data) {
		return callError(502, "invalid Hub tool response")
	}
	return json.RawMessage(data)
}

func callError(status int, message string) json.RawMessage {
	text, _ := json.Marshal(map[string]any{"status": status, "error": message})
	result, _ := json.Marshal(map[string]any{"content": []map[string]string{{"type": "text", "text": string(text)}}, "isError": true})
	return result
}

func errorMessage(data []byte) string {
	var response struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(data, &response) == nil && response.Error != "" {
		return response.Error
	}
	return "hub rejected request"
}

func (s *server) request(ctx context.Context, method, path string, fields map[string]any, headers ...http.Header) (int, []byte, error) {
	var body io.Reader
	if fields != nil {
		encoded, err := json.Marshal(fields)
		if err != nil {
			return 0, nil, err
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://agt"+path, body)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for _, header := range headers {
		for name, values := range header {
			req.Header[name] = values
		}
	}
	res, err := s.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, (2<<20)+1))
	if len(data) > 2<<20 {
		return 0, nil, fmt.Errorf("hub response too large")
	}
	return res.StatusCode, data, err
}
