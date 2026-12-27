package martllm

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/janekbaraniewski/openusage/internal/core"
)

func TestFetchBalance(t *testing.T) {
	for _, tt := range []struct {
		name      string
		code      int
		available float64
		want      core.Status
	}{
		{name: "available", code: 200, available: 10.25, want: core.StatusOK},
		{name: "low", code: 200, available: .50, want: core.StatusNearLimit},
		{name: "spent", code: 200, want: core.StatusLimited},
		{name: "unauthorized", code: 401, want: core.StatusAuth},
		{name: "throttled", code: 429, want: core.StatusLimited},
		{name: "unavailable", code: 503, want: core.StatusError},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/v1/balance" || r.Header.Get("Authorization") != "Bearer test-key" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				w.Header().Set("Retry-After", "90")
				w.WriteHeader(tt.code)
				if tt.code == http.StatusOK {
					fmt.Fprintf(w, `{"balance_usd":12.5,"held_usd":2.25,"available_usd":%f}`, tt.available)
				}
			}))
			defer server.Close()

			t.Setenv(apiKeyEnv, "test-key")
			snap, err := New().Fetch(context.Background(), core.AccountConfig{ID: "test", APIKeyEnv: apiKeyEnv, BaseURL: server.URL + "/v1/"})
			if err != nil || snap.Status != tt.want {
				t.Fatalf("status = %v, error %v; want %v", snap.Status, err, tt.want)
			}
			if tt.code == http.StatusOK {
				for key, want := range map[string]float64{"credit_balance": tt.available, "held_balance": 2.25, "total_balance": 12.5} {
					m := snap.Metrics[key]
					if m.Remaining == nil || *m.Remaining != want || m.Unit != "USD" {
						t.Errorf("%s = %+v, want %.2f USD", key, m, want)
					}
				}
			}
			if tt.code == http.StatusTooManyRequests && snap.NextPollNotBefore.IsZero() {
				t.Error("missing Retry-After deadline")
			}
		})
	}
}
