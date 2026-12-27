package telemetry

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
)

// Keep a bounded set of incremental views. The SQLite change journal
// determines freshness, including updates that leave row counts unchanged.
const usageViewCacheMaxEntries = 64

type usageViewCacheEntry struct {
	mu    sync.Mutex
	state *incrementalUsageState
}

type usageViewCacheStore struct {
	mu      sync.Mutex
	entries map[string]*usageViewCacheEntry
	// order tracks insertion order for FIFO eviction; we keep it cheap and
	// simple rather than building a full LRU.
	order []string
}

var globalUsageViewCache = &usageViewCacheStore{
	entries: make(map[string]*usageViewCacheEntry),
}

// usageViewCacheNamespace identifies the database backing a cache entry. It
// flows from ApplyCanonicalTelemetryViewWithOptions down into the loader so
// the cache survives the per-call sql.Open/Close lifecycle.
type usageViewCacheNamespace string

func usageViewCacheKey(namespace usageViewCacheNamespace, filter usageFilter) string {
	providers := strings.Join(normalizeProviderIDs(filter.ProviderIDs), ",")
	since := int64(0)
	windowKey := strings.TrimSpace(string(filter.WindowKey))
	if windowKey == "" && !filter.Since.IsZero() {
		since = filter.Since.UTC().UnixNano()
	}
	today := int64(0)
	if !filter.TodaySince.IsZero() {
		today = filter.TodaySince.UTC().UnixNano()
	}
	return fmt.Sprintf("%s|%s|%s|%s|%d|%d", namespace, providers, strings.TrimSpace(filter.AccountID), windowKey, since, today)
}

func (s *usageViewCacheStore) entry(key string) *usageViewCacheEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry := s.entries[key]; entry != nil {
		return entry
	}
	if len(s.order) == usageViewCacheMaxEntries {
		delete(s.entries, s.order[0])
		s.order = s.order[1:]
	}
	entry := &usageViewCacheEntry{}
	s.entries[key] = entry
	s.order = append(s.order, key)
	return entry
}

// reset is exposed for tests so they can run against a clean cache.
func (s *usageViewCacheStore) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = make(map[string]*usageViewCacheEntry)
	s.order = nil
}

func loadIncrementalUsageView(ctx context.Context, db *sql.DB, namespace usageViewCacheNamespace, filter usageFilter) (*telemetryUsageAgg, error) {
	entry := globalUsageViewCache.entry(usageViewCacheKey(namespace, filter))
	entry.mu.Lock()
	defer entry.mu.Unlock()

	if entry.state != nil {
		agg, handled, err := entry.state.applyChanges(ctx, db, filter)
		if handled {
			return agg, nil
		}
		if err != nil {
			entry.state = nil
			return nil, err
		}
	}
	state, agg, err := buildIncrementalUsageState(ctx, db, filter)
	if err != nil {
		entry.state = nil
		return nil, err
	}
	entry.state = state
	return agg, nil
}
