package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

type Client struct {
	binding Binding
	http    *http.Client
}

func NewClient(binding Binding) *Client {
	dialer := net.Dialer{}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, "unix", binding.Socket)
	}}
	return &Client{binding: binding, http: &http.Client{Transport: transport, Timeout: 5 * time.Second}}
}

func (c *Client) Close() { c.http.CloseIdleConnections() }

type HTTPError struct {
	Status  int
	Message string
}

func (e *HTTPError) Error() string { return fmt.Sprintf("callback HTTP %d: %s", e.Status, e.Message) }

func (c *Client) Apply(ctx context.Context, cb Callback) (Result, error) {
	var result Result
	if err := c.binding.Validate(); err != nil {
		return result, err
	}
	raw, err := json.Marshal(struct {
		Generation int64    `json:"generation"`
		Callback   Callback `json:"callback"`
	}{c.binding.Generation, cb})
	if err != nil {
		return result, err
	}
	address := fmt.Sprintf("http://agt/v1/workspaces/%d/roles/%d/instances/callback", c.binding.WorkspaceID, c.binding.RoleID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(raw))
	if err != nil {
		return result, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return result, err
	}
	defer res.Body.Close()
	decoder := json.NewDecoder(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		if err := decoder.Decode(&e); err != nil {
			e.Error = http.StatusText(res.StatusCode)
		}
		return result, &HTTPError{Status: res.StatusCode, Message: e.Error}
	}
	err = decoder.Decode(&result)
	return result, err
}
