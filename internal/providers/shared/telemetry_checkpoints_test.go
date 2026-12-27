package shared

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type checkpointTestStore map[string]string

func (m checkpointTestStore) MetaGet(_ context.Context, key string) (string, bool, error) {
	value, ok := m[key]
	return value, ok, nil
}

func (m checkpointTestStore) MetaSet(_ context.Context, key, value string) error {
	m[key] = value
	return nil
}

func TestTelemetryFileCheckpointAfterDurableIngest(t *testing.T) {
	ctx := context.Background()
	store := checkpointTestStore{}
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, []byte("first\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	first := TelemetryFileCheckpoints{Store: store}
	scope := first.Scope(ctx, "sessions")
	scope.Read(path, info, info.Size())
	if _, err := first.Finish(ctx, false); err != nil {
		t.Fatal(err)
	}
	restart := TelemetryFileCheckpoints{Store: store}
	if restart.Scope(ctx, "sessions").Contains(path, info) {
		t.Fatal("a failed ingest must replay the file")
	}
	scope.Read(path, info, info.Size())
	if _, err := first.Finish(ctx, true); err != nil {
		t.Fatal(err)
	}

	restart = TelemetryFileCheckpoints{Store: store}
	scope = restart.Scope(ctx, "sessions")
	if !scope.Contains(path, info) {
		t.Fatal("a durable checkpoint must survive restart")
	}
	if err := os.WriteFile(path, []byte("first\nsecond\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	newInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if scope.Contains(path, newInfo) {
		t.Fatal("a changed file must be collected again")
	}
	scope.Read(path, newInfo, newInfo.Size()-1)
	if scope.CollectHistory(time.Now().Add(-time.Minute)) {
		t.Fatal("expired budget allowed another cold read")
	}
	more, err := restart.Finish(ctx, true)
	if err != nil || !more || scope.Contains(path, newInfo) {
		t.Fatalf("unfinished file was checkpointed or catch-up was lost: pending=%v, error=%v", more, err)
	}
}
