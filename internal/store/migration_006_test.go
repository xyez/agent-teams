package store

import (
	"context"
	"database/sql"
	"io/fs"
	"path/filepath"
	"testing"
)

func TestDiscussionSchemaFromCleanAnd005(t *testing.T) {
	for _, prior := range []int{0, 5} {
		t.Run(string(rune('0'+prior)), func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "db")
			if prior == 5 {
				seedFeishu004(t, ctx, path)
				db, err := sql.Open("sqlite", path)
				if err != nil {
					t.Fatal(err)
				}
				migration, err := fs.ReadFile(migrations, "migrations/005_phase2_engineering.sql")
				if err != nil {
					t.Fatal(err)
				}
				if _, err = db.ExecContext(ctx, string(migration)+"; PRAGMA user_version=5;"); err != nil {
					t.Fatal(err)
				}
				db.Close()
			}
			db, err := Open(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var version int
			if err = db.Reader().QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != LatestSchemaVersion() {
				t.Fatal(version, err)
			}
			for _, table := range []string{"discussions", "discussion_participants", "discussion_posts"} {
				rows, err := db.Reader().QueryContext(ctx, "SELECT * FROM "+table+" LIMIT 0")
				if err != nil {
					t.Fatal(err)
				}
				rows.Close()
			}
			if prior == 5 {
				var chat string
				if err := db.Reader().QueryRowContext(ctx, "SELECT chat_id FROM feishu_bindings WHERE workspace_id=1").Scan(&chat); err != nil || chat != "oc_fixture" {
					t.Fatal(chat, err)
				}
			}
		})
	}
}
