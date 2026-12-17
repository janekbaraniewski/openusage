package opencode

import (
	"os"
	"path/filepath"
)

// openCodeDatabasePath resolves the default stable database path. The XDG
// specification requires an absolute data directory.
func openCodeDatabasePath(home string) string {
	dataHome := os.Getenv("XDG_DATA_HOME")
	if !filepath.IsAbs(dataHome) {
		if home == "" {
			return ""
		}
		dataHome = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(dataHome, "opencode", "opencode.db")
}

// LocalSourcePaths returns the on-disk locations the provider reads. Mirrors
// the defaults in DefaultCollectOptions (see telemetry.go); active-tool
// detection only needs to know whether any of these paths have recent
// activity.
func (p *Provider) LocalSourcePaths() []string {
	home, err := os.UserHomeDir()
	var paths []string
	if dbPath := openCodeDatabasePath(home); dbPath != "" {
		paths = append(paths, dbPath)
	}
	if err != nil || home == "" {
		return paths
	}
	return append(paths,
		filepath.Join(home, ".opencode", "events"),
		filepath.Join(home, ".opencode", "logs"),
		filepath.Join(home, ".local", "state", "opencode", "events"),
		filepath.Join(home, ".local", "state", "opencode", "logs"),
	)
}
