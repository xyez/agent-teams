package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFeishuWorkerAcceptsGlobalBotConfiguration(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "secret"), []byte("fixture-secret"), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "bot.json")
	if err := os.WriteFile(path, []byte(`{"app_id":"fixture-app","app_secret_file":"secret","operators":["ou_operator"]}`), 0600); err != nil {
		t.Fatal(err)
	}
	worker, creator, err := feishuWorker(path)
	if err != nil || worker == nil || creator == nil {
		t.Fatalf("global Bot config: worker=%v creator=%v err=%v", worker != nil, creator != nil, err)
	}
}

func TestDefaultFeishuConfigUsesXDGAndExplicitPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name, path        string
		explicit, present bool
		want              string
	}{
		{"default exists", "", false, true, "default"},
		{"default missing", "", false, false, ""},
		{"environment wins", "/fixture/env.json", false, true, "/fixture/env.json"},
		{"explicit flag wins", "/fixture/flag.json", true, true, "/fixture/flag.json"},
		{"explicit empty disables", "", true, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", dir)
			path := filepath.Join(dir, "agt", "feishu.json")
			if tc.present {
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(`{}`), 0600); err != nil {
					t.Fatal(err)
				}
			}
			got, err := defaultFeishuConfig(tc.path, tc.explicit)
			want := tc.want
			if want == "default" {
				want = path
			}
			if err != nil || got != want {
				t.Fatalf("path=%q want=%q err=%v", got, want, err)
			}
		})
	}
}
