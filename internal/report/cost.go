package report

import (
	"context"
	"time"

	"github.com/janekbaraniewski/openusage/internal/pricing"
)

// CostFunc resolves a USD cost for a single usage record. It is injected so the
// report layer stays testable and so callers can pick offline vs live pricing.
type CostFunc func(model string, input, output, cacheRead, cacheCreate, reasoning int) float64

// pricingLookupTimeout bounds a single dynamic pricing query.
const pricingLookupTimeout = 2 * time.Second

// PricingCost returns a CostFunc backed by the shared pricing resolver. It
// forwards the request context length (input + cache tokens) so long-context
// tier rates apply. Offline reports use bundled rates.
func PricingCost(offline bool) CostFunc {
	return func(model string, input, output, cacheRead, cacheCreate, reasoning int) float64 {
		if model == "" {
			return 0
		}
		ctxLen := input + cacheRead + cacheCreate
		var p *pricing.Price
		if offline {
			if bundled, ok := pricing.LookupOffline(model); ok {
				p = &bundled
			}
		} else {
			ctx, cancel := context.WithTimeout(context.Background(), pricingLookupTimeout)
			defer cancel()
			p, _ = pricing.DefaultResolver().Lookup(ctx, model, ctxLen)
		}
		return pricing.Estimate(p, ctxLen, pricing.Usage{
			InputTokens:      input,
			OutputTokens:     output,
			CacheReadTokens:  cacheRead,
			CacheWriteTokens: cacheCreate,
			ReasoningTokens:  reasoning,
		})
	}
}
