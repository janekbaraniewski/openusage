package martllm

import (
	"context"
	"fmt"
	"strings"

	"github.com/janekbaraniewski/openusage/internal/core"
	"github.com/janekbaraniewski/openusage/internal/providers/providerbase"
	"github.com/janekbaraniewski/openusage/internal/providers/shared"
)

const apiKeyEnv = "MARTLLM_API_KEY"

type Provider struct {
	providerbase.Base
}

func New() *Provider {
	return &Provider{Base: providerbase.New(core.ProviderSpec{
		ID: "martllm",
		Info: core.ProviderInfo{
			Name:         "MartLLM",
			Capabilities: []string{"balance_endpoint"},
			DocURL:       "https://martllm.com/docs/media",
		},
		Auth: core.ProviderAuthSpec{
			Type:             core.ProviderAuthTypeAPIKey,
			APIKeyEnv:        apiKeyEnv,
			DefaultAccountID: "martllm",
		},
		Setup: core.ProviderSetupSpec{
			Quickstart: []string{"Set " + apiKeyEnv + " to a MartLLM API key."},
		},
		CreditMetrics: map[string]core.BalanceSemantics{
			"credit_balance": core.BalancePoint,
		},
		Dashboard: providerbase.DefaultDashboard(
			providerbase.WithColorRole(core.DashboardColorRoleSky),
			providerbase.WithGaugePriority("credit_balance", "held_balance", "total_balance"),
			providerbase.WithMetricLabels(map[string]string{
				"credit_balance": "Available", "held_balance": "Held", "total_balance": "Total",
			}),
		),
	})}
}

func (p *Provider) Fetch(ctx context.Context, acct core.AccountConfig) (core.UsageSnapshot, error) {
	key, auth := shared.RequireAPIKey(acct, p.ID())
	if auth != nil {
		return *auth, nil
	}

	var balance struct {
		Available *float64 `json:"available_usd"`
		Held      *float64 `json:"held_usd"`
		Total     *float64 `json:"balance_usd"`
	}
	base := strings.TrimRight(shared.ResolveBaseURL(acct, "https://api.martllm.com"), "/")
	if !strings.HasSuffix(base, "/v1") {
		base += "/v1"
	}
	code, headers, err := shared.FetchJSON(ctx, base+"/balance", key, &balance, p.Client())
	snap := core.NewUsageSnapshot(p.ID(), acct.ID)
	if err != nil {
		shared.ApplyStatusFromCode(code, &snap, apiKeyEnv)
		if code == 429 || code >= 500 {
			shared.ApplyRetryAfter(headers, &snap)
		}
		if snap.Status == "" {
			snap.Status = core.StatusError
			snap.Message = fmt.Sprintf("balance: %v", err)
		}
		return snap, nil
	}
	if balance.Available == nil || balance.Held == nil || balance.Total == nil {
		snap.Status = core.StatusError
		snap.Message = "balance response is missing amounts"
		return snap, nil
	}

	snap.Metrics["credit_balance"] = core.Metric{Remaining: balance.Available, Unit: "USD", Window: "current"}
	snap.Metrics["held_balance"] = core.Metric{Remaining: balance.Held, Unit: "USD", Window: "current"}
	snap.Metrics["total_balance"] = core.Metric{Remaining: balance.Total, Unit: "USD", Window: "current"}
	snap.Status = core.StatusOK
	snap.Message = fmt.Sprintf("$%.2f available", *balance.Available)
	switch {
	case *balance.Available <= 0:
		snap.Status = core.StatusLimited
	case *balance.Available < 1:
		snap.Status = core.StatusNearLimit
	}
	return snap, nil
}
