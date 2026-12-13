package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSSECatalogRefreshVersionReconnectAndSingleOutputOwner(t *testing.T) {
	var version atomic.Value
	version.Store("v1")
	reads := make(chan string, 16)
	connections := make(chan string, 4)
	type command struct {
		id         int
		kind       string
		disconnect bool
	}
	commands := make(chan command)
	listener, err := net.Listen("unix", filepath.Join(t.TempDir(), "hub.sock"))
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/workspaces/1/mcp/tools":
			current := version.Load().(string)
			reads <- current
			fmt.Fprintf(w, `{"version":%q,"tools":[{"name":%q,"inputSchema":{"type":"object"}}]}`, current, "opaque_"+current)
		case "/v1/workspaces/1/events/subscribe":
			connections <- r.Header.Get("Last-Event-ID")
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			for {
				select {
				case <-r.Context().Done():
					return
				case command := <-commands:
					if command.disconnect {
						return
					}
					fmt.Fprintf(w, "id: %d\ndata: {\"type\":%q}\n\n", command.id, command.kind)
					w.(http.Flusher).Flush()
				}
			}
		default:
			t.Errorf("unexpected request %s", r.URL)
		}
	})}
	go server.Serve(listener)
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	input, send := io.Pipe()
	defer send.Close()
	output, write := io.Pipe()
	defer output.Close()
	frames := make(chan map[string]json.RawMessage, 16)
	go func() {
		defer close(frames)
		decoder := json.NewDecoder(output)
		for {
			var frame map[string]json.RawMessage
			if err := decoder.Decode(&frame); err != nil {
				if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
					t.Error(err)
				}
				return
			}
			frames <- frame
		}
	}()
	done := make(chan error, 1)
	go func() {
		defer write.Close()
		done <- Serve(ctx, input, write, Config{Socket: listener.Addr().String(), Workspace: 1, Role: 2, Generation: 3})
	}()
	next := func() map[string]json.RawMessage {
		t.Helper()
		select {
		case frame := <-frames:
			return frame
		case <-time.After(4 * time.Second):
			t.Fatal("missing protocol frame")
			return nil
		}
	}
	waitRead := func(want string) {
		t.Helper()
		select {
		case got := <-reads:
			if got != want {
				t.Fatalf("catalog %s want %s", got, want)
			}
		case <-time.After(4 * time.Second):
			t.Fatal("missing catalog read")
		}
	}
	waitConnection := func(want string) {
		t.Helper()
		select {
		case got := <-connections:
			if got != want {
				t.Fatalf("Last-Event-ID=%q want %q", got, want)
			}
		case <-time.After(4 * time.Second):
			t.Fatal("missing SSE connection")
		}
	}
	sendRPC := func(raw string) {
		t.Helper()
		if _, err := io.WriteString(send, raw+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	waitConnection("0")
	waitRead("v1")
	sendRPC(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	init := next()
	if !strings.Contains(string(init["result"]), `"listChanged":true`) {
		t.Fatal(init)
	}
	sendRPC(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	sendRPC(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if frame := next(); string(frame["id"]) != "2" {
		t.Fatalf("initial baseline notified: %v", frame)
	}
	waitRead("v1")
	version.Store("v2")
	commands <- command{id: 1, kind: "role.updated"}
	sendRPC(`{"jsonrpc":"2.0","id":3,"method":"ping"}`)
	notification, response := false, false
	for range 2 {
		frame := next()
		if string(frame["method"]) == `"notifications/tools/list_changed"` {
			notification = true
		} else if string(frame["id"]) == "3" {
			response = true
		} else {
			t.Fatalf("interleaved/invalid stdout: %v", frame)
		}
	}
	if !notification || !response {
		t.Fatal("concurrent ping/catalog change lost a frame")
	}
	waitRead("v2")
	commands <- command{id: 2, kind: "role.updated"}
	waitRead("v2")
	sendRPC(`{"jsonrpc":"2.0","id":4,"method":"ping"}`)
	if frame := next(); string(frame["id"]) != "4" {
		t.Fatalf("unchanged version notified: %v", frame)
	}
	commands <- command{id: 3, kind: "message.queued"}
	version.Store("v3")
	commands <- command{disconnect: true}
	waitConnection("3")
	waitRead("v3")
	if frame := next(); string(frame["method"]) != `"notifications/tools/list_changed"` {
		t.Fatalf("reconnect without events did not refresh: %v", frame)
	}
	commands <- command{disconnect: true}
	waitConnection("3")
	waitRead("v3")
	sendRPC(`{"jsonrpc":"2.0","id":5,"method":"ping"}`)
	if frame := next(); string(frame["id"]) != "5" {
		t.Fatalf("same-version reconnect notified: %v", frame)
	}
	cancel()
	send.Close()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancellation result: %v", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("proxy cancellation hung")
	}
}

func TestCatalogEventFilterAdvancesOnlyCompleteCursor(t *testing.T) {
	raw := "id: 1\ndata: {\"type\":\"message.queued\"}\n\nid: 2\ndata: {\"type\":\"role.created\"}\n\nid: 3\ndata: {\"type\":\"role.updated\"}\n\nid: 4\ndata: {\"type\":\"role.deleted\"}\n\nid: 5\ndata: {\"type\":\"role.updated\"}\n"
	signals := 0
	after := scanCatalogEvents(strings.NewReader(raw), 0, func() { signals++ })
	if after != 4 || signals != 1 {
		t.Fatalf("cursor=%d signals=%d", after, signals)
	}
}
