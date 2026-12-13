package tmux

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestSessionConfigDefaultsAndIdentifier(t *testing.T) {
	for _, raw := range []string{"", `null`, `{}`, `{"tmux_session":""}`} {
		if got, err := SessionFromConfig(json.RawMessage(raw)); err != nil || got != "agt" {
			t.Fatalf("%q => %q %v", raw, got, err)
		}
	}
	for _, name := range []string{"team-1", "Team_2", strings.Repeat("a", 64)} {
		raw, _ := json.Marshal(map[string]string{"tmux_session": name})
		if got, err := SessionFromConfig(raw); err != nil || got != name {
			t.Fatalf("%q => %q %v", name, got, err)
		}
	}
	for _, name := range []string{"-bad", "bad.name", "bad:name", "space name", strings.Repeat("a", 65)} {
		raw, _ := json.Marshal(map[string]string{"tmux_session": name})
		if _, err := SessionFromConfig(raw); err == nil {
			t.Errorf("accepted %q", name)
		}
		if _, err := New("", t.TempDir(), "/db", name); err == nil {
			t.Errorf("constructor accepted %q", name)
		}
	}
	if _, err := SessionFromConfig(json.RawMessage(`{"tmux_session":3}`)); err == nil {
		t.Fatal("accepted non-string session")
	}
	if got := AttachCommand("", "team-1"); got != "tmux a -t team-1" {
		t.Fatal(got)
	}
	if got := AttachCommand("/tmp/test socket", "team-1"); got != "tmux -S '/tmp/test socket' a -t team-1" {
		t.Fatal(got)
	}
}

func TestTwoSessionsPreserveOwnershipAndShutdownScope(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	first, err := New(filepath.Join(dir, "socket"), dir, filepath.Join(dir, "db"), "first")
	if err != nil {
		t.Fatal(err)
	}
	second, err := New(filepath.Join(dir, "socket"), dir, filepath.Join(dir, "db"), "second")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = first.run(ctx, "kill-server") })
	a, err := first.EnsureGeneration(ctx, "top", OverviewBinding(1), "sleep", "120")
	if err != nil {
		t.Fatal(err)
	}
	b, err := second.EnsureGeneration(ctx, "top", OverviewBinding(2), "sleep", "120")
	if err != nil {
		t.Fatal(err)
	}
	if a.Session != "first" || b.Session != "second" || a.Pane == b.Pane {
		t.Fatalf("bindings %+v %+v", a, b)
	}
	if err := first.Select(ctx, "top"); err != nil {
		t.Fatal(err)
	}
	if err := first.Down(ctx, 2); err == nil {
		t.Fatal("accepted foreign workspace shutdown")
	}
	foreign, err := New(filepath.Join(dir, "socket"), dir, filepath.Join(dir, "foreign-db"), "first")
	if err != nil {
		t.Fatal(err)
	}
	if err := foreign.Down(ctx, 1); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("foreign owner down: %v", err)
	}
	if err := first.Down(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if got, err := second.Lookup(ctx, "top"); err != nil || got != b {
		t.Fatalf("other session changed: %+v %v", got, err)
	}
	if err := second.Down(ctx, 2); err != nil {
		t.Fatal(err)
	}
}

func TestSessionNameDefaultsAndValidatesIdentifier(t *testing.T) {
	for _, tc := range []struct {
		input, want string
		invalid     bool
	}{
		{"", "agt", false}, {"team-1", "team-1", false}, {"Team_2", "Team_2", false}, {strings.Repeat("a", 64), strings.Repeat("a", 64), false},
		{"-bad", "", true}, {"bad.name", "", true}, {"bad:name", "", true}, {"space name", "", true}, {strings.Repeat("a", 65), "", true},
	} {
		got, err := SessionName(tc.input)
		if (err != nil) != tc.invalid || got != tc.want {
			t.Errorf("%q -> %q %v", tc.input, got, err)
		}
	}
}
