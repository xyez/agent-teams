package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestFeishuCreateGroupForwardsWorkspaceAndName(t *testing.T) {
	var output bytes.Buffer
	a := app{workspace: 5, out: &output}
	a.client = &client{http: &http.Client{Transport: overviewTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != "POST" || r.URL.Path != "/v1/workspaces/5/feishu/create-group" {
			t.Fatalf("%s %s", r.Method, r.URL.Path)
		}
		var input struct{ Name string }
		requireCLI(t, json.NewDecoder(r.Body).Decode(&input))
		if input.Name != "custom group" {
			t.Fatal(input)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"chat_id":"oc_new","created":true}`))}, nil
	})}}
	requireCLI(t, a.feishu(context.Background(), []string{"create-group", "--name", "custom group"}))
	if !strings.Contains(output.String(), `"chat_id":"oc_new"`) {
		t.Fatal(output.String())
	}
}
