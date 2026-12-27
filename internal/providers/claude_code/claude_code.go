package claude_code

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/janekbaraniewski/openusage/internal/core"
	"github.com/janekbaraniewski/openusage/internal/pricing"
	"github.com/janekbaraniewski/openusage/internal/providers/providerbase"
	"github.com/janekbaraniewski/openusage/internal/providers/shared"
)

type Provider struct {
	providerbase.Base
	mu                  sync.Mutex
	usageAPICache       *usageResponse // last successful Usage API response
	lastUsageAuthSource string         // name of the usageAuthSource that last succeeded; empty until a first success
	usageAPIFetchedAt   time.Time      // when usageAPICache was last refreshed from the network
	usageAPIRetryAt     time.Time      // no usage API call before this (429/5xx backoff)
	usageAPIFailures    int            // consecutive throttled usage API responses

	jsonlCacheMu sync.Mutex
	jsonlCache   map[string]*jsonlCacheEntry // keyed by file path

	// convAgg memoises the cross-file merge (dedup, 5h block chain) and the
	// reduced all-time totals for the last set of file entries. Guarded by
	// jsonlCacheMu.
	convAgg *conversationAggCache

	// nowFn overrides the wall clock used for today/7d/5h-block windows.
	// Tests set it to pin golden values; nil means time.Now.
	nowFn func() time.Time

	telemetryCacheMu             sync.Mutex
	telemetryCache               map[string]*telemetryCacheEntry // keyed by file path
	telemetryBaselineInitialized bool
	telemetryCheckpoints         shared.TelemetryFileCheckpoints
}

// jsonlCacheEntry caches parsed conversation records for a single JSONL file.
// The cache is invalidated when the file's mtime or size changes.
type jsonlCacheEntry struct {
	modTime time.Time
	size    int64
	records []conversationRecord // stably sorted by timestamp

	// Precomputed per-record dedup keys: usageKeys[i] is "" when record i has
	// no usage; toolKeys[i][j] is "" when content item j is not a tool_use.
	usageKeys []string
	toolKeys  [][]string

	// This file's contribution to the all-time aggregates, excluding the
	// records that lost cross-file dedup (lostUsage / lostTools, ascending).
	// Rebuilt only when those sets or the pricing generation change.
	allTime   *conversationAllTime
	costs     []float64 // per-record estimated cost for dedup winners
	lostUsage []int
	lostTools []toolSlot
	priceGen  uint64
}

// telemetryCacheEntry tracks the last parsed position for a single JSONL file.
// When a file grows append-only, only new lines are parsed and emitted.
type telemetryCacheEntry struct {
	modTime  time.Time
	size     int64
	byteSize int64 // file size at last parse (for incremental seek)
}

func New() *Provider {
	return &Provider{
		Base: providerbase.New(core.ProviderSpec{
			ID: "claude_code",
			Info: core.ProviderInfo{
				Name: "Claude Code CLI",
				Capabilities: []string{
					"local_stats", "daily_activity", "model_tokens",
					"account_info", "jsonl_conversations", "5h_billing_blocks",
					"cost_estimation", "burn_rate", "session_tracking",
				},
				DocURL: "https://code.claude.com/",
			},
			Auth: core.ProviderAuthSpec{
				Type: core.ProviderAuthTypeLocal,
			},
			Setup: core.ProviderSetupSpec{
				Quickstart: []string{
					"Install Claude Code and authenticate in the CLI.",
					"Ensure Claude Code local stats/config files are readable.",
				},
			},
			Dashboard: dashboardWidget(),
		}),
	}
}

type statsCache struct {
	Version                     int                   `json:"version"`
	LastComputedDate            string                `json:"lastComputedDate"`
	DailyActivity               []dailyActivity       `json:"dailyActivity"`
	DailyModelTokens            []dailyTokens         `json:"dailyModelTokens"`
	ModelUsage                  map[string]modelUsage `json:"modelUsage"`
	TotalSessions               int                   `json:"totalSessions"`
	TotalMessages               int                   `json:"totalMessages"`
	TotalSpeculationTimeSavedMs int64                 `json:"totalSpeculationTimeSavedMs"`
	LongestSession              *longestSession       `json:"longestSession"`
	FirstSessionDate            string                `json:"firstSessionDate"`
	HourCounts                  map[string]int        `json:"hourCounts"`
}

type dailyActivity struct {
	Date          string `json:"date"`
	MessageCount  int    `json:"messageCount"`
	SessionCount  int    `json:"sessionCount"`
	ToolCallCount int    `json:"toolCallCount"`
}

type dailyTokens struct {
	Date          string         `json:"date"`
	TokensByModel map[string]int `json:"tokensByModel"`
}

type modelUsage struct {
	InputTokens              int     `json:"inputTokens"`
	OutputTokens             int     `json:"outputTokens"`
	CacheReadInputTokens     int     `json:"cacheReadInputTokens"`
	CacheCreationInputTokens int     `json:"cacheCreationInputTokens"`
	WebSearchRequests        int     `json:"webSearchRequests"`
	CostUSD                  float64 `json:"costUSD"`
	ContextWindow            int     `json:"contextWindow"`
	MaxOutputTokens          int     `json:"maxOutputTokens"`
}

type longestSession struct {
	SessionID    string `json:"sessionId"`
	Duration     int64  `json:"duration"`
	MessageCount int    `json:"messageCount"`
	Timestamp    string `json:"timestamp"`
}

type accountConfig struct {
	HasAvailableSubscription bool                       `json:"hasAvailableSubscription"`
	OAuthAccount             *oauthAcct                 `json:"oauthAccount"`
	S1MAccessCache           map[string]s1mAccess       `json:"s1mAccessCache"`
	S1MNonSubscriberAccess   map[string]s1mAccess       `json:"s1mNonSubscriberAccessCache"`
	ClaudeCodeFirstTokenDate string                     `json:"claudeCodeFirstTokenDate"`
	SubscriptionNoticeCount  int                        `json:"subscriptionNoticeCount"`
	PenguinModeOrgEnabled    bool                       `json:"penguinModeOrgEnabled"`
	ClientDataCache          *clientDataCache           `json:"clientDataCache"`
	SkillUsage               map[string]skillUsageEntry `json:"skillUsage"`
	NumStartups              int                        `json:"numStartups"`
	InstallMethod            string                     `json:"installMethod"`
}

type oauthAcct struct {
	AccountUUID           string `json:"accountUuid"`
	EmailAddress          string `json:"emailAddress"`
	OrganizationUUID      string `json:"organizationUuid"`
	HasExtraUsageEnabled  bool   `json:"hasExtraUsageEnabled"`
	BillingType           string `json:"billingType"`
	DisplayName           string `json:"displayName"`
	AccountCreatedAt      string `json:"accountCreatedAt"`
	SubscriptionCreatedAt string `json:"subscriptionCreatedAt"`
}

type s1mAccess struct {
	HasAccess             bool  `json:"hasAccess"`
	HasAccessNotAsDefault bool  `json:"hasAccessNotAsDefault"`
	Timestamp             int64 `json:"timestamp"`
}

type clientDataCache struct {
	Data      interface{} `json:"data"`
	Timestamp int64       `json:"timestamp"`
}

type skillUsageEntry struct {
	UsageCount int   `json:"usageCount"`
	LastUsedAt int64 `json:"lastUsedAt"`
}

type settingsConfig struct {
	Model      string `json:"model"`
	StatusLine *struct {
		Type    string `json:"type"`
		Command string `json:"command"`
	} `json:"statusLine"`
	AlwaysThinkingEnabled bool `json:"alwaysThinkingEnabled"`
}

type jsonlEntry struct {
	Type      string    `json:"type"`
	SessionID string    `json:"sessionId"`
	Timestamp string    `json:"timestamp"`
	RequestID string    `json:"requestId,omitempty"`
	UUID      string    `json:"uuid,omitempty"`
	Message   *jsonlMsg `json:"message,omitempty"`
	Subtype   string    `json:"subtype,omitempty"`
	Version   string    `json:"version,omitempty"`
	CWD       string    `json:"cwd,omitempty"`
	// CostUSD is the pre-computed cost Claude Code occasionally records on the
	// entry. It powers the "display"/"auto" cost modes used by the headless
	// report subcommands; the default "calculate" mode ignores it and recomputes
	// from tokens.
	CostUSD *float64 `json:"costUSD,omitempty"`
}

type jsonlMsg struct {
	ID         string         `json:"id,omitempty"`
	Model      string         `json:"model"`
	Role       string         `json:"role"`
	StopReason *string        `json:"stop_reason"`
	Usage      *jsonlUsage    `json:"usage,omitempty"`
	Content    []jsonlContent `json:"content,omitempty"`
}

type jsonlContent struct {
	Type  string `json:"type"`
	ID    string `json:"id,omitempty"`
	Name  string `json:"name,omitempty"`
	Input any    `json:"input,omitempty"`
}

type jsonlUsage struct {
	InputTokens              int              `json:"input_tokens"`
	CacheCreationInputTokens int              `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int              `json:"cache_read_input_tokens"`
	OutputTokens             int              `json:"output_tokens"`
	ReasoningTokens          int              `json:"reasoning_tokens"`
	ServiceTier              string           `json:"service_tier"`
	InferenceGeo             string           `json:"inference_geo"`
	CacheCreation            *cacheBreakdown  `json:"cache_creation,omitempty"`
	ServerToolUse            *serverToolUsage `json:"server_tool_use,omitempty"`
}

type cacheBreakdown struct {
	Ephemeral5mInputTokens int `json:"ephemeral_5m_input_tokens"`
	Ephemeral1hInputTokens int `json:"ephemeral_1h_input_tokens"`
}

type serverToolUsage struct {
	WebSearchRequests int `json:"web_search_requests"`
	WebFetchRequests  int `json:"web_fetch_requests"`
}

// localPricing is the offline-fallback rate sheet used when the dynamic
// pricing package cannot resolve a model (offline, all upstreams down).
type localPricing struct {
	InputPerMillion       float64
	OutputPerMillion      float64
	CacheReadPerMillion   float64
	CacheCreatePerMillion float64
}

var modelPricing = map[string]localPricing{
	"opus": {
		InputPerMillion:       15.0,
		OutputPerMillion:      75.0,
		CacheReadPerMillion:   1.50,
		CacheCreatePerMillion: 18.75,
	},
	"sonnet": {
		InputPerMillion:       3.0,
		OutputPerMillion:      15.0,
		CacheReadPerMillion:   0.30,
		CacheCreatePerMillion: 3.75,
	},
	"haiku": {
		InputPerMillion:       0.80,
		OutputPerMillion:      4.0,
		CacheReadPerMillion:   0.08,
		CacheCreatePerMillion: 1.0,
	},
}

func findPricing(model string) localPricing {
	lower := strings.ToLower(model)
	for _, family := range []string{"opus", "haiku", "sonnet"} {
		if strings.Contains(lower, family) {
			return modelPricing[family]
		}
	}
	return modelPricing["sonnet"]
}

// priceLookup is the indirection used by estimateCost to query the dynamic
// pricing package. Tests override this to inject fixtures or force the
// hardcoded-family fallback path.
var priceLookup = func(ctx context.Context, model string, ctxLen int) (*pricing.Price, error) {
	return pricing.DefaultResolver().Lookup(ctx, model, ctxLen)
}

// priceGeneration reports the pricing resolver's table generation. Cached
// per-file cost aggregates are rebuilt when it changes.
var priceGeneration = func() uint64 {
	return pricing.DefaultResolver().Generation()
}

// priceLookupTimeout bounds the dynamic pricing query so a slow or hung
// upstream cannot stall a Fetch.
const priceLookupTimeout = 2 * time.Second

func estimateCost(model string, u *jsonlUsage) float64 {
	if u == nil {
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), priceLookupTimeout)
	defer cancel()
	// contextLen is the request's prompt size (input + cache tokens). Anthropic
	// charges higher long-context rates above 200k tokens, so feed it to the
	// pricing layer to select the right tier override instead of always using
	// the base rate.
	ctxLen := u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
	if p, err := priceLookup(ctx, model, ctxLen); err == nil && p != nil {
		return pricing.Estimate(p, ctxLen, claudePricingUsage(u))
	}
	return estimateCostOffline(model, u)
}

func claudePricingUsage(u *jsonlUsage) pricing.Usage {
	return pricing.Usage{
		InputTokens:      u.InputTokens,
		OutputTokens:     u.OutputTokens,
		CacheReadTokens:  u.CacheReadInputTokens,
		CacheWriteTokens: u.CacheCreationInputTokens,
		ReasoningTokens:  u.ReasoningTokens,
	}
}

func estimateCostOffline(model string, u *jsonlUsage) float64 {
	if u == nil {
		return 0
	}
	if p, ok := pricing.LookupOffline(model); ok {
		ctxLen := u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
		return pricing.Estimate(&p, ctxLen, claudePricingUsage(u))
	}
	// Keep family estimates for models outside the bundled catalog.
	p := findPricing(model)
	cost := float64(u.InputTokens) * p.InputPerMillion / 1_000_000
	cost += float64(u.OutputTokens) * p.OutputPerMillion / 1_000_000
	cost += float64(u.CacheReadInputTokens) * p.CacheReadPerMillion / 1_000_000
	cost += float64(u.CacheCreationInputTokens) * p.CacheCreatePerMillion / 1_000_000
	return cost
}

type modelUsageTotals struct {
	input       float64
	output      float64
	cached      float64
	cacheCreate float64
	cache5m     float64
	cache1h     float64
	reasoning   float64
	cost        float64
	webSearch   float64
	webFetch    float64
	sessions    float64
}

const (
	billingBlockDuration      = 5 * time.Hour
	maxModelUsageSummaryItems = 6
)

func (p *Provider) DetailWidget() core.DetailWidget {
	return core.CodingToolDetailWidget(true)
}

// HasChanged reports whether any of the local data sources have been modified since the given time.
func (p *Provider) HasChanged(acct core.AccountConfig, since time.Time) (bool, error) {
	home, _ := os.UserHomeDir()
	claudeDir := filepath.Join(home, ".claude")
	if override := acct.Hint("claude_dir", ""); override != "" {
		claudeDir = override
		home = filepath.Dir(claudeDir)
	}

	normalizeLegacyPaths(&acct)
	return shared.AnyPathModifiedAfter([]string{
		filepath.Join(claudeDir, "projects"),
		filepath.Join(home, ".config", "claude", "projects"),
		acct.Path("stats_cache", ""),
		acct.Path("account_config", filepath.Join(home, ".claude.json")),
		filepath.Join(claudeDir, "settings.json"),
	}, since), nil
}

func (p *Provider) Fetch(ctx context.Context, acct core.AccountConfig) (core.UsageSnapshot, error) {
	if strings.TrimSpace(acct.Provider) == "" {
		acct.Provider = p.ID()
	}
	snap := core.UsageSnapshot{
		ProviderID:  p.ID(),
		AccountID:   acct.ID,
		Timestamp:   time.Now(),
		Status:      core.StatusOK,
		Metrics:     make(map[string]core.Metric),
		Raw:         make(map[string]string),
		Resets:      make(map[string]time.Time),
		DailySeries: make(map[string][]core.TimePoint),
	}

	home, _ := os.UserHomeDir()
	claudeDir := filepath.Join(home, ".claude")
	if override := acct.Hint("claude_dir", ""); override != "" {
		claudeDir = override
		home = filepath.Dir(claudeDir) // derive "home" from the override
	}

	normalizeLegacyPaths(&acct)
	statsPath := acct.Path("stats_cache", "")
	accountPath := acct.Path("account_config", "")

	if accountPath == "" {
		accountPath = filepath.Join(home, ".claude.json")
	}

	var hasData bool

	statsCandidates := buildStatsCandidates(statsPath, claudeDir, home)
	snap.Raw["stats_candidates"] = strings.Join(statsCandidates, ", ")
	var statsErr error
	for _, candidate := range statsCandidates {
		if err := p.readStats(candidate, &snap); err != nil {
			statsErr = err
			continue
		}
		hasData = true
		snap.Raw["stats_path"] = candidate
		statsErr = nil
		break
	}
	if statsErr != nil {
		snap.Raw["stats_error"] = statsErr.Error()
	}

	if err := p.readAccount(accountPath, &snap); err != nil {
		snap.Raw["account_error"] = err.Error()
	} else {
		hasData = true
	}

	settingsPath := filepath.Join(claudeDir, "settings.json")
	if err := p.readSettings(settingsPath, &snap); err != nil {
		snap.Raw["settings_error"] = err.Error()
	}

	projectsDir := filepath.Join(claudeDir, "projects")
	newProjectsDir := filepath.Join(home, ".config", "claude", "projects")

	if err := p.readConversationJSONL(projectsDir, newProjectsDir, &snap); err != nil {
		snap.Raw["jsonl_error"] = err.Error()
	} else {
		hasData = true
	}

	if orgUUID, ok := snap.Raw["organization_uuid"]; ok && orgUUID != "" {
		if err := p.readUsageAPI(ctx, orgUUID, &snap); err != nil {
			snap.Raw["usage_api_error"] = err.Error()
		} else {
			hasData = true
		}
	}

	normalizeModelUsage(&snap)

	if !hasData {
		snap.Status = core.StatusError
		snap.Message = "No Claude Code stats data accessible"
		return snap, nil
	}

	snap.Message = "Claude Code CLI · costs are API-equivalent estimates, not subscription charges"
	return snap, nil
}

// usageAuthSource is one way of authenticating against the usage API.
// prepare resolves credentials and, on success, returns the URL to call and
// a closure that applies auth headers to the request; it errs without
// making a request if the credential it needs (cookies, an OAuth token)
// isn't available.
type usageAuthSource struct {
	name    string
	prepare func() (url string, setAuth func(*http.Request), err error)
}

// usageAuthSources lists the auth sources in priority order: cookie/org
// (macOS desktop app) first, then the CLI's own OAuth token as the fallback
// used everywhere the desktop app's session cookies aren't available.
func (p *Provider) usageAuthSources(orgUUID string) []usageAuthSource {
	return []usageAuthSource{
		{
			name: "cookie",
			prepare: func() (string, func(*http.Request), error) {
				cookies, err := getClaudeSessionCookies()
				if err != nil {
					return "", nil, err
				}
				url := fmt.Sprintf("https://claude.ai/api/organizations/%s/usage", orgUUID)
				return url, cookieAuthHeaders(cookies), nil
			},
		},
		{
			name: "oauth",
			prepare: func() (string, func(*http.Request), error) {
				token, err := readClaudeCodeOAuthToken()
				if err != nil {
					return "", nil, err
				}
				return oauthUsageURL, oauthAuthHeaders(token), nil
			},
		},
	}
}

// cookieAuthHeaders builds the auth closure for the cookie/org usage source:
// the desktop app's session cookies plus the browser-shaped headers the
// claude.ai endpoint expects. Kept separate from getClaudeSessionCookies so
// the header scheme can be tested without macOS keychain/cookie access.
func cookieAuthHeaders(cookies map[string]string) func(*http.Request) {
	return func(req *http.Request) {
		var cookieParts []string
		for name, value := range cookies {
			cookieParts = append(cookieParts, fmt.Sprintf("%s=%s", name, value))
		}
		req.Header.Set("Cookie", strings.Join(cookieParts, "; "))
		req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
		req.Header.Set("Referer", "https://claude.ai/settings/usage")
		req.Header.Set("anthropic-client-platform", "web_claude_ai")
	}
}

// oauthAuthHeaders builds the auth closure for the OAuth usage source: the
// Claude Code CLI's own bearer token. Kept separate from
// readClaudeCodeOAuthToken so the header scheme can be tested without a
// credentials file on disk.
func oauthAuthHeaders(token string) func(*http.Request) {
	return func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	}
}

// readUsageAPI resolves usage data through one of usageAuthSources. Once a
// source has succeeded, it's pinned (p.lastUsageAuthSource) and later calls
// go straight to it instead of re-probing every source on every poll; if the
// pinned source stops working, the pin is cleared so the next call re-scans
// all sources from scratch.
func (p *Provider) readUsageAPI(ctx context.Context, orgUUID string, snap *core.UsageSnapshot) error {
	now := time.Now()
	if wait, throttled := p.usageAPIHold(now); wait {
		if p.applyCachedUsage(snap) {
			return nil
		}
		if throttled {
			return fmt.Errorf("usage API backing off after HTTP 429/5xx")
		}
	}

	sources := p.usageAuthSources(orgUUID)

	if pinned := p.getLastUsageAuthSource(); pinned != "" {
		src, ok := findUsageAuthSource(sources, pinned)
		if ok {
			err := p.tryUsageAuthSource(ctx, src, snap)
			if err == nil {
				return nil
			}
			// A 429/5xx says nothing about the auth method: keep the pin and
			// back off instead of falling through to the other sources.
			if p.noteUsageAPIThrottle(err) {
				if p.applyCachedUsage(snap) {
					return nil
				}
				return err
			}
			p.setLastUsageAuthSource("")
		}
		if p.applyCachedUsage(snap) {
			return nil
		}
		return fmt.Errorf("%s auth source (previously successful) failed and no cached usage available", pinned)
	}

	var errs []string
	for _, src := range sources {
		err := p.tryUsageAuthSource(ctx, src, snap)
		if err == nil {
			return nil
		}
		errs = append(errs, fmt.Sprintf("%s: %v", src.name, err))
		if p.noteUsageAPIThrottle(err) {
			// The source authenticated but the API is throttling: remember
			// it and stop probing the rest.
			p.setLastUsageAuthSource(src.name)
			break
		}
	}

	if p.applyCachedUsage(snap) {
		return nil
	}
	return fmt.Errorf("all usage API sources failed: %s", strings.Join(errs, "; "))
}

// usageAPIMinInterval is how long a fetched usage response is served from
// memory before the API is called again. The quota windows it reports (5h,
// 7d) move slowly, and the endpoint rate-limits aggressive callers.
var usageAPIMinInterval = 3 * time.Minute

const (
	usageAPIBackoffBase = time.Minute
	usageAPIBackoffMax  = 30 * time.Minute
)

// usageAPIHold reports whether the usage API should not be called now,
// either because the cache is fresh (TTL) or because of a 429/5xx backoff.
func (p *Provider) usageAPIHold(now time.Time) (hold, throttled bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if now.Before(p.usageAPIRetryAt) {
		return true, true
	}
	if p.usageAPICache != nil && now.Sub(p.usageAPIFetchedAt) < usageAPIMinInterval {
		return true, false
	}
	return false, false
}

// noteUsageAPIThrottle records exponential backoff (honouring Retry-After)
// when err is a 429/5xx and reports whether it was one.
func (p *Provider) noteUsageAPIThrottle(err error) bool {
	var statusErr *usageAPIStatusError
	if !errors.As(err, &statusErr) || !statusErr.Throttled() {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.usageAPIFailures++
	wait := usageAPIBackoffBase
	for i := 1; i < p.usageAPIFailures && wait < usageAPIBackoffMax; i++ {
		wait *= 2
	}
	if statusErr.RetryAfter > wait {
		wait = statusErr.RetryAfter
	}
	if wait > usageAPIBackoffMax {
		wait = usageAPIBackoffMax
	}
	p.usageAPIRetryAt = time.Now().Add(wait)
	return true
}

func findUsageAuthSource(sources []usageAuthSource, name string) (usageAuthSource, bool) {
	for _, src := range sources {
		if src.name == name {
			return src, true
		}
	}
	return usageAuthSource{}, false
}

// tryUsageAuthSource attempts a single auth source. On success it applies
// the fetched usage to snap and pins the source for subsequent calls.
func (p *Provider) tryUsageAuthSource(ctx context.Context, src usageAuthSource, snap *core.UsageSnapshot) error {
	url, setAuth, err := src.prepare()
	if err != nil {
		return err
	}
	usage, err := fetchUsageAPIWithAuth(ctx, url, setAuth)
	if err != nil {
		return err
	}
	p.applyFetchedUsage(usage, snap, src.name)
	p.setLastUsageAuthSource(src.name)
	return nil
}

// applyFetchedUsage records a freshly fetched usage response as the shared
// cache and applies it to snap. source names which auth source produced it
// (e.g. "cookie", "oauth").
func (p *Provider) applyFetchedUsage(usage *usageResponse, snap *core.UsageSnapshot, source string) {
	p.setCachedUsage(usage)
	applyUsageResponse(usage, snap, time.Now())
	cacheFiveHourFromSnapshot(snap)
	snap.Raw["usage_api_ok"] = "true"
	snap.Raw["usage_api_source"] = source
}

// applyCachedUsage applies the last cached usage response to snap, if any,
// reporting whether a cached value was available.
func (p *Provider) applyCachedUsage(snap *core.UsageSnapshot) bool {
	cached := p.getCachedUsage()
	if cached == nil {
		return false
	}
	applyUsageResponse(cached, snap, time.Now())
	snap.Raw["usage_api_cached"] = "true"
	return true
}

// cacheFiveHourFromSnapshot persists the freshly-resolved 5h usage % to the
// shared disk cache. Surfaces that render under a tight time budget (the tmux
// status bar, the statusline) cannot afford the slow live usage fetch, so any
// full fetch — most importantly the daemon's 30s poll — warms this fallback
// for them. Best-effort: a missing metric or unwritable cache is ignored.
func cacheFiveHourFromSnapshot(snap *core.UsageSnapshot) {
	if snap == nil {
		return
	}
	if m, ok := snap.Metrics["usage_five_hour"]; ok && m.Used != nil {
		WriteFiveHourCache(*m.Used)
	}
}

func (p *Provider) getCachedUsage() *usageResponse {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.usageAPICache
}

func (p *Provider) setCachedUsage(u *usageResponse) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.usageAPICache = u
	p.usageAPIFetchedAt = time.Now()
	p.usageAPIRetryAt = time.Time{}
	p.usageAPIFailures = 0
}

func (p *Provider) getLastUsageAuthSource() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lastUsageAuthSource
}

func (p *Provider) setLastUsageAuthSource(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lastUsageAuthSource = name
}
