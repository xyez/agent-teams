package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func watchCatalog(ctx context.Context, client *http.Client, config Config, updates chan<- Config) {
	signal := func() {
		select {
		case updates <- config:
		default:
		}
	}
	var after int64
	delay := time.Second
	for ctx.Err() == nil {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://agt/v1/workspaces/%d/events/subscribe", config.Workspace), nil)
		if err != nil {
			return
		}
		req.Header.Set("Last-Event-ID", strconv.FormatInt(after, 10))
		response, err := client.Do(req)
		if err == nil {
			if response.StatusCode == http.StatusOK {
				delay = time.Second
				signal()
				after = scanCatalogEvents(response.Body, after, signal)
			}
			response.Body.Close()
		}
		if ctx.Err() != nil {
			return
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		delay = min(delay*2, 30*time.Second)
	}
}

func scanCatalogEvents(input io.Reader, after int64, signal func()) int64 {
	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 4096), 2<<20)
	var id int64
	var data []string
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if id > 0 {
				after = id
			}
			var event struct {
				Type string `json:"type"`
			}
			if json.Unmarshal([]byte(strings.Join(data, "\n")), &event) == nil {
				switch event.Type {
				case "role.updated":
					signal()
				}
			}
			id, data = 0, nil
			continue
		}
		if value, ok := strings.CutPrefix(line, "id:"); ok {
			id, _ = strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		}
		if value, ok := strings.CutPrefix(line, "data:"); ok {
			data = append(data, strings.TrimSpace(value))
		}
	}
	return after
}
