package store

import (
	"context"
	"database/sql"
	"io/fs"
	"path/filepath"
	"testing"
)

func TestPoolSchemaFromCleanAnd007(t *testing.T) {
	for _, prior := range []bool{false, true} {
		t.Run(map[bool]string{false: "clean", true: "007"}[prior], func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "db")
			if prior {
				seedFeishu004(t, ctx, path)
				db, err := sql.Open("sqlite", path)
				if err != nil {
					t.Fatal(err)
				}
				for _, name := range []string{"005_phase2_engineering.sql", "006_discussions.sql", "007_subtasks.sql"} {
					raw, err := fs.ReadFile(migrations, "migrations/"+name)
					if err != nil {
						t.Fatal(err)
					}
					if _, err = db.ExecContext(ctx, string(raw)); err != nil {
						t.Fatal(err)
					}
				}
				if _, err = db.ExecContext(ctx, `INSERT INTO tasks(id,workspace_id,owner_role_id,state,handoff_json,updated_at,allow_subtasks) VALUES(1,1,1,'open','{"goal":"preserved"}','fixture',1); PRAGMA user_version=7;`); err != nil {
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
			if err := db.Reader().QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != 8 {
				t.Fatal(version, err)
			}
			rows, err := db.Reader().QueryContext(ctx, "SELECT pool FROM tasks LIMIT 0")
			if err != nil {
				t.Fatal(err)
			}
			rows.Close()
			if prior {
				var pool, handoff string
				var allow bool
				if err := db.Reader().QueryRowContext(ctx, "SELECT pool,handoff_json,allow_subtasks FROM tasks WHERE id=1").Scan(&pool, &handoff, &allow); err != nil || pool != "" || !allow || handoff != `{"goal":"preserved"}` {
					t.Fatal(pool, handoff, allow, err)
				}
			}
		})
	}
}
