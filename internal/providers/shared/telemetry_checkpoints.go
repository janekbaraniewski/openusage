package shared

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"os"
	"slices"
	"time"
)

// TelemetryCheckpointSource can advance its durable file checkpoints once each
// event from the collection cycle has been written to SQLite or the spool.
type TelemetryCheckpointSource interface {
	FinishTelemetryCollection(context.Context, bool) (bool, error)
}

type telemetryFileStamp struct {
	Size     int64
	Modified time.Time
	Revision string
}

// TelemetryFileCheckpoints remembers fully read files across daemon restarts.
// Callers serialize access with their existing collector lock.
type TelemetryFileCheckpoints struct {
	Store  TelemetryStateStore
	scopes map[string]*TelemetryCheckpointScope
}

type TelemetryCheckpointScope struct {
	files    map[string]telemetryFileStamp
	pending  map[string]telemetryFileStamp
	dirty    bool
	deferred bool
}

func (c *TelemetryFileCheckpoints) Scope(ctx context.Context, key string) *TelemetryCheckpointScope {
	if c.Store == nil {
		return nil
	}
	if scope := c.scopes[key]; scope != nil {
		return scope
	}
	if c.scopes == nil {
		c.scopes = make(map[string]*TelemetryCheckpointScope)
	}
	scope := &TelemetryCheckpointScope{}
	if data, found, err := c.Store.MetaGet(ctx, key); err == nil && found {
		if err := json.Unmarshal([]byte(data), &scope.files); err != nil {
			scope.files = nil
		}
	}
	if scope.files == nil {
		scope.files = make(map[string]telemetryFileStamp)
	}
	c.scopes[key] = scope
	return scope
}

// CollectHistory reports whether the daemon can start another archived file
// in this pass. Direct collectors (such as CLI reports) read the full history.
func (s *TelemetryCheckpointScope) CollectHistory(start time.Time) bool {
	if s == nil || time.Since(start) < 1500*time.Millisecond {
		return true
	}
	s.deferred = true
	return false
}

// RecentTelemetryFiles orders cold work so new usage is imported first.
func RecentTelemetryFiles(files map[string]os.FileInfo) []string {
	paths := slices.Collect(maps.Keys(files))
	slices.SortFunc(paths, func(a, b string) int {
		if order := files[b].ModTime().Compare(files[a].ModTime()); order != 0 {
			return order
		}
		return cmp.Compare(a, b)
	})
	return paths
}

func (s *TelemetryCheckpointScope) Contains(path string, info os.FileInfo) bool {
	if s == nil {
		return false
	}
	stamp, found := s.files[path]
	return found && stamp.Size == info.Size() && stamp.Modified.Equal(info.ModTime())
}

// ContainsRevision and RecordRevision track a database and its WAL together.
func (s *TelemetryCheckpointScope) ContainsRevision(path, revision string) bool {
	return s != nil && revision != "" && s.files[path].Revision == revision
}

func (s *TelemetryCheckpointScope) RecordRevision(path, revision string) {
	if s != nil && revision != "" {
		s.stage(path, telemetryFileStamp{Revision: revision})
	}
}

// Read stages a checkpoint after a successful scan of an unchanged file. A
// partial trailing line is retried once the file grows and its stamp changes.
func (s *TelemetryCheckpointScope) Read(path string, info os.FileInfo) {
	if s == nil {
		return
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(after, info) || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		return
	}
	s.stage(path, telemetryFileStamp{Size: info.Size(), Modified: info.ModTime()})
}

func (s *TelemetryCheckpointScope) stage(path string, stamp telemetryFileStamp) {
	if s.pending == nil {
		s.pending = make(map[string]telemetryFileStamp)
	}
	s.pending[path] = stamp
}

func (c *TelemetryFileCheckpoints) Finish(ctx context.Context, committed bool) (catchingUp bool, err error) {
	for _, scope := range c.scopes {
		if committed && len(scope.pending) > 0 {
			maps.Copy(scope.files, scope.pending)
			scope.dirty = true
		}
		scope.pending = nil
		catchingUp = catchingUp || scope.deferred
		scope.deferred = false
	}
	for key, scope := range c.scopes {
		if !scope.dirty {
			continue
		}
		raw, err := json.Marshal(scope.files)
		if err != nil {
			return catchingUp, err
		}
		if err := c.Store.MetaSet(ctx, key, string(raw)); err != nil {
			return catchingUp, err
		}
		scope.dirty = false
	}
	return catchingUp, nil
}
