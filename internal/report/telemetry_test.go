package report

import (
	"math"
	"testing"
	"time"

	"github.com/janekbaraniewski/openusage/internal/core"
	"github.com/janekbaraniewski/openusage/internal/pricing"
	"github.com/janekbaraniewski/openusage/internal/providers/shared"
)

func i64(v int64) *int64      { return &v }
func f64(v float64) *float64  { return &v }
func tsAt(s string) time.Time { t, _ := time.Parse(time.RFC3339, s); return t }

func TestFromTelemetry_MapsMessageUsage(t *testing.T) {
	events := []shared.TelemetryEvent{
		{
			EventType:  shared.TelemetryEventTypeMessageUsage,
			OccurredAt: tsAt("2026-06-01T10:00:00Z"),
			ProviderID: "codex",
			ModelRaw:   "gpt-5-codex",
			SessionID:  "s1",
			TokenUsage: core.TokenUsage{InputTokens: i64(1000), OutputTokens: i64(200), CostUSD: f64(0.5)},
		},
		// tool_usage event must be ignored
		{EventType: shared.TelemetryEventTypeToolUsage, OccurredAt: tsAt("2026-06-01T10:01:00Z"), ProviderID: "codex"},
		// zero-usage, zero-cost message must be skipped
		{EventType: shared.TelemetryEventTypeMessageUsage, OccurredAt: tsAt("2026-06-01T10:02:00Z"), ProviderID: "codex"},
	}
	got := FromTelemetry(events, "codex", nil)
	if len(got) != 1 {
		t.Fatalf("got %d events, want 1", len(got))
	}
	e := got[0]
	if e.Provider != "codex" || e.Model != "gpt-5-codex" || e.Session != "s1" {
		t.Errorf("bad mapping: %+v", e)
	}
	if e.Input != 1000 || e.Output != 200 || e.Cost != 0.5 {
		t.Errorf("bad tokens/cost: %+v", e)
	}
}

func TestFromTelemetry_ComputesCostWhenAbsent(t *testing.T) {
	events := []shared.TelemetryEvent{{
		EventType:  shared.TelemetryEventTypeMessageUsage,
		OccurredAt: tsAt("2026-06-01T10:00:00Z"),
		ProviderID: "gemini_cli",
		ModelRaw:   "gemini-2.5-pro",
		TokenUsage: core.TokenUsage{InputTokens: i64(1_000_000)},
	}}
	// inject a deterministic cost func ($2 per 1M input)
	cost := func(model string, in, out, cr, cc, re int) float64 { return float64(in) * 2.0 / 1e6 }
	got := FromTelemetry(events, "gemini_cli", cost)
	if len(got) != 1 || got[0].Cost != 2.0 {
		t.Fatalf("expected computed cost 2.0, got %+v", got)
	}
}

func TestFromTelemetry_CodexTokenBuckets(t *testing.T) {
	usage := core.TokenUsage{
		InputTokens:     i64(3000),
		OutputTokens:    i64(30),
		CacheReadTokens: i64(2700),
		ReasoningTokens: i64(8),
		TotalTokens:     i64(3030),
	}
	recordedUsage := usage
	recordedUsage.CostUSD = f64(0.5)
	withoutTotal := usage
	withoutTotal.TotalTokens = nil
	disjointUsage := usage
	disjointUsage.TotalTokens = i64(5738)
	price := &pricing.Price{
		InputCostPerMillion:     2,
		OutputCostPerMillion:    10,
		CacheReadCostPerMillion: 0.1,
	}
	tests := []struct {
		name, provider, eventProvider string
		usage                         core.TokenUsage
		wantInput, wantOutput         int
		wantTotal                     int
		wantCost                      float64
	}{
		{
			name: "Codex includes cached input and reasoning output", provider: "codex", usage: usage,
			wantInput: 300, wantOutput: 22, wantTotal: 3030, wantCost: 0.00117,
		},
		{
			name: "Codex preserves recorded cost", eventProvider: "codex", usage: recordedUsage,
			wantInput: 300, wantOutput: 22, wantTotal: 3030, wantCost: 0.5,
		},
		{
			name: "Codex normalizes without a recorded total", provider: "codex", usage: withoutTotal,
			wantInput: 300, wantOutput: 22, wantTotal: 3030, wantCost: 0.00117,
		},
		{
			name: "missing Codex input and output totals", provider: "codex",
			usage:     core.TokenUsage{CacheReadTokens: usage.CacheReadTokens, ReasoningTokens: usage.ReasoningTokens},
			wantTotal: 2708, wantCost: 0.00035,
		},
		{
			name: "Codex total confirms disjoint buckets", provider: "codex",
			usage: core.TokenUsage{
				InputTokens: i64(60), OutputTokens: i64(20), CacheReadTokens: i64(20), TotalTokens: i64(100),
			},
			wantInput: 60, wantOutput: 20, wantTotal: 100, wantCost: 0.000322,
		},
		{
			name: "other providers keep disjoint buckets", provider: "gemini_cli", usage: disjointUsage,
			wantInput: 3000, wantOutput: 30, wantTotal: 5738, wantCost: 0.00665,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cost := func(_ string, in, out, cr, cc, re int) float64 {
				if tt.usage.CostUSD != nil {
					t.Fatal("pricing called despite recorded cost")
				}
				return pricing.Estimate(price, in+cr+cc, pricing.Usage{
					InputTokens: in, OutputTokens: out, CacheReadTokens: cr,
					CacheWriteTokens: cc, ReasoningTokens: re,
				})
			}
			got := FromTelemetry([]shared.TelemetryEvent{{
				EventType:  shared.TelemetryEventTypeMessageUsage,
				OccurredAt: tsAt("2026-06-01T10:00:00Z"),
				ProviderID: tt.eventProvider,
				ModelRaw:   "test-model",
				TokenUsage: tt.usage,
			}}, tt.provider, cost)
			if len(got) != 1 {
				t.Fatalf("got %d events, want 1", len(got))
			}
			totals := Build(got, Options{Kind: KindDaily}).Totals
			wantCached := derefInt(tt.usage.CacheReadTokens)
			wantReasoning := derefInt(tt.usage.ReasoningTokens)
			if totals.Input != tt.wantInput || totals.Output != tt.wantOutput ||
				totals.CacheRead != wantCached || totals.Reasoning != wantReasoning || totals.TotalTokens != tt.wantTotal {
				t.Errorf("tokens = %d input, %d output, %d cached, %d reasoning, %d total; want %d input, %d output, %d cached, %d reasoning, %d total",
					totals.Input, totals.Output, totals.CacheRead, totals.Reasoning, totals.TotalTokens,
					tt.wantInput, tt.wantOutput, wantCached, wantReasoning, tt.wantTotal)
			}
			if math.Abs(totals.Cost-tt.wantCost) > 1e-12 {
				t.Errorf("cost = $%.8f, want $%.8f", totals.Cost, tt.wantCost)
			}
		})
	}
}

func TestPricingCost_OfflineReturnsZero(t *testing.T) {
	c := PricingCost(true)
	if got := c("gpt-5", 1000, 1000, 0, 0, 0); got != 0 {
		t.Errorf("offline cost = %v, want 0", got)
	}
}
