package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRefreshOverviewsChecksHubDatabaseBeforeDiscoveringTargets(t *testing.T) {
	dir := t.TempDir()
	database := filepath.Join(dir, "db")
	requireCLI(t, os.WriteFile(database, nil, 0600))
	var calls int
	a := app{db: database, socket: filepath.Join(dir, "hub.sock"), out: io.Discard, client: &client{http: &http.Client{Transport: overviewTestTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Path != "/healthz" {
			t.Fatalf("discovered targets on foreign Hub: %s", r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(fmt.Sprintf(`{"database":%q}`, filepath.Join(dir, "foreign-db"))))}, nil
	})}}}
	if err := a.refreshOverviews(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "owns database") || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestRefreshOverviewsAcceptsNoSubarguments(t *testing.T) {
	a := app{}
	if err := a.refreshOverviews(context.Background(), []string{"extra"}); err == nil || !strings.Contains(err.Error(), "usage:") {
		t.Fatal(err)
	}
}

func TestRefreshOverviewsRuntimeArgs(t *testing.T) {
	a := app{workspace: 1, config: "/one.json", configExplicit: true}
	for _, id := range []int64{2, 3} {
		args := strings.Join(a.runtimeArgs(id), " ")
		if strings.Contains(args, "--config") || !strings.Contains(args, fmt.Sprintf("--workspace %d", id)) {
			t.Fatalf("workspace %d: %s", id, args)
		}
	}
}
