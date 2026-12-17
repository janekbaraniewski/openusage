package opencode

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestOpenCodeTelemetryDataPaths(t *testing.T) {
	home := t.TempDir()
	dataHome := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	for _, tt := range []struct {
		name, xdg, root string
	}{
		{"custom", dataHome, dataHome},
		{"unset", "", filepath.Join(home, ".local", "share")},
		{"relative", "relative/data", filepath.Join(home, ".local", "share")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("XDG_DATA_HOME", tt.xdg)
			p := New()
			want := filepath.Join(tt.root, "opencode", "opencode.db")
			if got := p.DefaultCollectOptions().Paths["db_path"]; got != want {
				t.Errorf("default db_path = %q, want %q", got, want)
			}
			if got := p.LocalSourcePaths(); !slices.Contains(got, want) {
				t.Errorf("LocalSourcePaths() = %v, want the database path %q", got, want)
			}
		})
	}
}

func TestOpenCodeCollectFindsXDGDatabaseWithoutAnExplicitPath(t *testing.T) {
	home := t.TempDir()
	dataHome := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("OPENUSAGE_OPENCODE_BASELINE_EXISTING", "")

	dir := filepath.Join(dataHome, "opencode")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", filepath.Join(dir, "opencode.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	stmts := []string{
		`CREATE TABLE session (id TEXT PRIMARY KEY, directory TEXT NOT NULL)`,
		`CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL, data TEXT NOT NULL)`,
		`INSERT INTO session VALUES ('session-1', '/synthetic/project')`,
		`INSERT INTO message VALUES ('message-1', 'session-1', 1771754400000, 1771754405000, '{"role":"assistant","providerID":"openrouter","modelID":"test","tokens":{"total":15,"input":10,"output":5}}')`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	p := New()
	got, err := p.Collect(context.Background(), p.DefaultCollectOptions())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].TotalTokens == nil || *got[0].TotalTokens != 15 {
		t.Fatalf("Collect() = %+v, want one event with 15 tokens", got)
	}
}
