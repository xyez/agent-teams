package store

import (
	"context"
	"database/sql"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

func TestV1DeadlineMigrationPreservesFractionalOrder(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	migration, err := fs.ReadFile(migrations, "migrations/001_initial.sql")
	if err != nil {
		t.Fatal(err)
	}
	fixture := string(migration) + `
	PRAGMA user_version=1;
	INSERT INTO workspaces(id,key,root_path,created_at) VALUES(1,'w','/fixture','a');
	INSERT INTO roles(id,workspace_id,name,cli) VALUES(1,1,'r','fixture');
	INSERT INTO tasks(workspace_id,owner_role_id,state,deadline_at,updated_at) VALUES
	  (1,1,'open','2026-12-07T15:00:00.01Z','a'),
	  (1,1,'open','2026-12-07T15:00:00Z','a'),
	  (1,1,'open','2026-12-07T15:00:00.001Z','a'),
	  (1,1,'open','2026-12-07T15:00:00.000000001Z','a');`
	if _, err := old.ExecContext(ctx, fixture); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Reader().QueryContext(ctx, "SELECT deadline_at FROM tasks ORDER BY deadline_at")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			t.Fatal(err)
		}
		got = append(got, strings.TrimPrefix(value, "2026-12-07T15:00:00"))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if value := strings.Join(got, ","); value != ".000000000Z,.000000001Z,.001000000Z,.010000000Z" {
		t.Fatalf("fractional deadline order changed: %s", value)
	}
}
