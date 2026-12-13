// Package doctor checks the installed workspace without repairing or writing it.
package doctor

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"

	"agent-teams/internal/store"
	"golang.org/x/sys/unix"
)

const (
	OK   = "OK"
	Warn = "WARN"
	Fail = "FAIL"
)

type Check struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
	Action string `json:"action,omitempty"`
}

func checked(name, detail, action string, err error) Check {
	if err != nil {
		return Check{Name: name, Status: Fail, Detail: err.Error(), Action: action}
	}
	return Check{Name: name, Status: OK, Detail: detail}
}

func Database(ctx context.Context, path string) []Check {
	path, err := filepath.Abs(path)
	if err != nil {
		return []Check{checked("sqlite", "", "Correct the database path and rerun agt doctor.", err)}
	}
	uri := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return []Check{checked("sqlite", "", "Correct the database path and rerun agt doctor.", err)}
	}
	defer db.Close()

	var journal string
	journalErr := db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journal)
	if journalErr == nil && journal != "wal" {
		journalErr = fmt.Errorf("journal mode is %q; expected WAL", journal)
	}
	var version int
	versionErr := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version)
	expected := store.LatestSchemaVersion()
	if versionErr == nil && version != expected {
		versionErr = fmt.Errorf("schema version %d, this binary expects %d", version, expected)
	}
	return []Check{
		checked("sqlite.wal", "WAL is enabled", "Check the database path, then run agt up with the matching binary.", journalErr),
		checked("sqlite.migration", fmt.Sprintf("schema version %d", expected), "Use the binary matching the database schema and run agt up to apply supported migrations.", versionErr),
	}
}

type Health struct {
	OK       bool   `json:"ok"`
	Database string `json:"database"`
	PID      int    `json:"pid"`
}

func Hub(database, socket string, health Health, err error) []Check {
	canonical, canonicalErr := filepath.EvalSymlinks(database)
	if err == nil {
		err = canonicalErr
	}
	if err == nil && (!health.OK || health.PID <= 0 || health.Database != canonical) {
		err = fmt.Errorf("hub reported database %q and pid %d, expected %q and a live process", health.Database, health.PID, canonical)
	}
	healthCheck := checked("hub.socket", fmt.Sprintf("%s, hub pid %d", socket, health.PID),
		"Check the hub socket and database paths and run agt up.", err)
	if err != nil {
		return []Check{healthCheck, {Name: "hub.single-instance", Status: Warn, Detail: "hub identity unavailable", Action: "Resolve hub.socket and rerun agt doctor."}}
	}
	err = errors.Join(heldLease(canonical+".lock"), heldLease(socket+".lock"))
	return []Check{healthCheck, checked("hub.single-instance", "database and socket leases are held",
		"Inspect the hub log and restart the managed instance with agt down and agt up.", err)}
}

func heldLease(path string) error {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("read lease %s: %w", path, err)
	}
	defer unix.Close(fd)
	err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
	switch {
	case errors.Is(err, unix.EWOULDBLOCK):
		return nil
	case err == nil:
		return fmt.Errorf("lease is unheld: %s", path)
	default:
		return fmt.Errorf("inspect lease %s: %w", path, err)
	}
}
