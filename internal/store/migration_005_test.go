package store

import (
	"context"
	"database/sql"
	"io/fs"
	"path/filepath"
	"testing"
)

func TestPhaseTwoSchemaFromCleanAndFeishu004(t *testing.T) {
	for _, prior := range []struct {
		name    string
		version int
	}{
		{"clean", 0},
		{"feishu_004", 4},
	} {
		t.Run(prior.name, func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "phase-two.db")
			if prior.version == 4 {
				seedFeishu004(t, ctx, path)
			}
			db, err := Open(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if LatestSchemaVersion() < 5 {
				t.Fatalf("bundled schema = %d, want at least 5", LatestSchemaVersion())
			}
			var version int
			if err := db.Reader().QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != LatestSchemaVersion() {
				t.Fatalf("schema = %d, err = %v, want %d", version, err, LatestSchemaVersion())
			}
			for _, query := range []string{
				"SELECT overview_fingerprint FROM feishu_bindings LIMIT 0",
				"SELECT root_message_id, card_fingerprint FROM feishu_role_topics LIMIT 0",
				"SELECT launch_json FROM instances LIMIT 0",
				"SELECT policy_snapshot_json, reviewer_role_id, review_version FROM tasks LIMIT 0",
				"SELECT revision, version, state FROM document_sync LIMIT 0",
			} {
				rows, err := db.Reader().QueryContext(ctx, query)
				if err != nil {
					t.Fatalf("%s: %v", query, err)
				}
				rows.Close()
			}
			if prior.version == 4 {
				var chat, topic, fingerprint string
				var cursor int64
				err := db.Reader().QueryRowContext(ctx, `SELECT b.chat_id,b.last_seq,t.topic_id,t.card_fingerprint
					FROM feishu_bindings b JOIN feishu_role_topics t USING (workspace_id)
					WHERE b.workspace_id=1 AND t.role_id=1`).Scan(&chat, &cursor, &topic, &fingerprint)
				if err != nil || chat != "oc_fixture" || cursor != 12 || topic != "omt_fixture" || fingerprint != "role-fingerprint" {
					t.Fatalf("Feishu mapping after upgrade = %q %d %q %q, err = %v", chat, cursor, topic, fingerprint, err)
				}
			}
		})
	}
}

func seedFeishu004(t *testing.T, ctx context.Context, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, name := range []string{"001_initial", "002_lifecycle", "003_native_callbacks", "004_feishu_projection"} {
		migration, err := fs.ReadFile(migrations, "migrations/"+name+".sql")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, string(migration)); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}
	_, err = db.ExecContext(ctx, `
		PRAGMA user_version=4;
		INSERT INTO workspaces(id,key,root_path,created_at) VALUES(1,'fixture','/fixture','fixture');
		INSERT INTO roles(id,workspace_id,name,cli) VALUES(1,1,'role','codex');
		INSERT INTO feishu_bindings(workspace_id,chat_id,last_seq) VALUES(1,'oc_fixture',12);
		INSERT INTO feishu_role_topics(workspace_id,role_id,topic_id,root_message_id,card_fingerprint)
			VALUES(1,1,'omt_fixture','om_fixture','role-fingerprint');
	`)
	if err != nil {
		t.Fatal(err)
	}
}
