package telemetry

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/janekbaraniewski/openusage/internal/core"
)

func TestUsageViewCacheKey_UsesStableRollingWindowIdentity(t *testing.T) {
	namespace := usageViewCacheNamespace("stable-window")
	first := usageFilter{
		ProviderIDs: []string{"codex"},
		Since:       time.Date(2026, 7, 17, 12, 0, 0, 1, time.UTC),
		WindowKey:   core.TimeWindow30d,
	}
	second := first
	second.Since = first.Since.Add(5 * time.Second)
	if usageViewCacheKey(namespace, first) != usageViewCacheKey(namespace, second) {
		t.Fatal("rolling cutoff movement must not create a new read-model cache entry")
	}
}

func TestUsageViewCacheFollowsEventChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "telemetry.db")
	store, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	filter := usageFilter{ProviderIDs: []string{"openrouter"}}
	check := func(wantCount int64, wantCost float64) {
		t.Helper()
		agg, err := loadUsageViewForFilter(ctx, store.DB(), usageViewCacheNamespace(path), filter)
		if err != nil {
			t.Fatal(err)
		}
		if agg.EventCount != wantCount || agg.Activity.TotalCost != wantCost {
			t.Fatalf("aggregate events/cost = %d/%f, want %d/%f", agg.EventCount, agg.Activity.TotalCost, wantCount, wantCost)
		}
	}

	check(0, 0)
	result, err := store.Ingest(ctx, IngestRequest{
		SourceSystem: "openrouter", SourceChannel: SourceChannelSQLite, EventType: EventTypeMessageUsage,
		ProviderID: "openrouter", OccurredAt: time.Now(), MessageID: "m1",
	})
	if err != nil {
		t.Fatal(err)
	}
	check(1, 0)
	for _, cost := range []float64{1, 2} {
		if _, err := store.DB().Exec(`UPDATE usage_events SET cost_usd = ? WHERE event_id = ?`, cost, result.EventID); err != nil {
			t.Fatal(err)
		}
		check(1, cost)
	}
	if _, err := store.DB().Exec(`DELETE FROM usage_events WHERE event_id = ?`, result.EventID); err != nil {
		t.Fatal(err)
	}
	check(0, 0)
}
