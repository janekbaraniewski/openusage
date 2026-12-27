package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/janekbaraniewski/openusage/internal/core"
	"github.com/janekbaraniewski/openusage/internal/exporter"
	"github.com/janekbaraniewski/openusage/internal/providers"
	"github.com/janekbaraniewski/openusage/internal/providers/shared"
	"github.com/janekbaraniewski/openusage/internal/telemetry"
)

type Service struct {
	cfg Config
	ctx context.Context

	store            *telemetry.Store
	pipeline         *telemetry.Pipeline
	quotaIngest      *telemetry.QuotaSnapshotIngestor
	providerByID     map[string]core.UsageProvider
	telemetrySources map[string]shared.TelemetrySource
	exp              *exporter.Exporter

	spoolMu     sync.Mutex // guards spool filesystem operations (read/write/cleanup)
	logThrottle *core.LogThrottle

	rmCache       *readModelCache
	dataIngested  atomic.Bool   // set when new data is ingested; read model loop skips refresh when clean
	lastIngestAt  atomic.Int64  // UnixNano of the most recent ingest; lets readers refresh only when data changed
	dataVersion   atomic.Uint64 // increments after each successful ingest so HTTP caches refresh only when stale
	collectNow    chan struct{} // coalesced source-change requests consumed by the single collect loop
	pollScheduler *PollScheduler

	pollStateMu sync.Mutex
	pollState   map[string]*providerPollState // per-account change detection state

	// clock provides the wall-clock used for snapshot timestamps and any
	// state that needs to be reproducible in tests. Defaults to
	// core.SystemClock{}; tests can override via WithClock.
	clock core.Clock

	// accounts caches the resolved account set; use accountsCache().
	accountsOnce sync.Once
	accounts     *accountsCache
}

func (s *Service) markDataIngested() {
	if s == nil {
		return
	}
	s.dataVersion.Add(1)
	s.dataIngested.Store(true)
	s.lastIngestAt.Store(time.Now().UnixNano())
}

// now is the canonical "what time is it?" hook for the daemon. Code that
// stamps snap.Timestamp, persists state, or computes deadlines should call
// this rather than time.Now(). Pure observability paths (request duration
// logging) can keep time.Now() — they don't need to be deterministic.
func (s *Service) now() time.Time {
	if s.clock != nil {
		return s.clock.Now()
	}
	return time.Now()
}

// ingestedSince reports whether any data was ingested after t. A zero
// lastIngestAt (nothing ingested yet) reports false.
func (s *Service) ingestedSince(t time.Time) bool {
	last := s.lastIngestAt.Load()
	return last > 0 && last > t.UnixNano()
}

func RunServer(cfg Config) error {
	if !cfg.Verbose {
		log.SetOutput(io.Discard)
	}

	// Pull in API keys / settings captured at `daemon install` time. No-op when
	// the var is already set in the environment (e.g. injected by systemd/launchd
	// or exported in the shell); the primary beneficiary is the Windows scheduled
	// task, which can't inject an env file itself.
	LoadServiceEnv()

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	svc, err := startService(ctx, cfg)
	if err != nil {
		return err
	}
	defer svc.Close()

	<-ctx.Done()
	svc.infof("daemon_stop", "reason=signal")
	return nil
}

func startService(ctx context.Context, cfg Config) (*Service, error) {
	if strings.TrimSpace(cfg.RoutineListenAddr) != "" {
		if strings.TrimSpace(cfg.RoutineToken) == "" {
			return nil, fmt.Errorf("routine report listener requires OPENUSAGE_ROUTINE_TOKEN")
		}
		if strings.TrimSpace(cfg.RoutineAccountID) == "" {
			return nil, fmt.Errorf("routine report listener requires a configured Claude Code account")
		}
	}
	memLimit := applyDaemonMemoryLimit()
	if strings.TrimSpace(cfg.DBPath) == "" {
		defaultDBPath, err := telemetry.DefaultDBPath()
		if err != nil {
			return nil, err
		}
		cfg.DBPath = defaultDBPath
	}
	if strings.TrimSpace(cfg.SpoolDir) == "" {
		defaultSpoolDir, err := telemetry.DefaultSpoolDir()
		if err != nil {
			return nil, err
		}
		cfg.SpoolDir = defaultSpoolDir
	}
	if strings.TrimSpace(cfg.SocketPath) == "" {
		defaultSocketPath, err := telemetry.DefaultSocketPath()
		if err != nil {
			return nil, err
		}
		cfg.SocketPath = defaultSocketPath
	}
	if cfg.CollectInterval <= 0 {
		cfg.CollectInterval = 20 * time.Second
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 30 * time.Second
	}

	store, err := telemetry.OpenStore(cfg.DBPath)
	if err != nil {
		return nil, fmt.Errorf("open daemon telemetry store: %w", err)
	}
	if err := store.RunMigrations(ctx); err != nil {
		log.Printf("[daemon] warning: migrations failed: %v", err)
	}

	var exp *exporter.Exporter
	if cfg.Export.Target != "" {
		if e, err := exporter.New(cfg.Export); err != nil {
			log.Printf("exporter: init failed: %v", err)
		} else {
			exp = e
		}
	}

	telemetrySources := telemetrySourcesBySystem()
	for _, source := range telemetrySources {
		if stateful, ok := source.(shared.TelemetryStatefulSource); ok {
			stateful.SetTelemetryStateStore(store)
		}
	}
	svc := &Service{
		cfg:              cfg,
		ctx:              ctx,
		store:            store,
		pipeline:         telemetry.NewPipeline(store, telemetry.NewSpool(cfg.SpoolDir)),
		quotaIngest:      telemetry.NewQuotaSnapshotIngestor(store),
		providerByID:     providersByID(),
		telemetrySources: telemetrySources,
		exp:              exp,
		logThrottle:      core.NewLogThrottle(200, 10*time.Minute),
		rmCache:          newReadModelCache(),
		collectNow:       make(chan struct{}, 1),
		pollScheduler:    newPollScheduler(cfg.PollInterval),
		pollState:        make(map[string]*providerPollState),
		clock:            core.SystemClock{},
	}

	svc.infof(
		"daemon_start",
		"socket=%s db=%s spool=%s collect_interval=%s poll_interval=%s collectors=%d providers=%d mem_limit_mb=%d",
		svc.cfg.SocketPath,
		svc.cfg.DBPath,
		svc.cfg.SpoolDir,
		svc.cfg.CollectInterval,
		svc.cfg.PollInterval,
		len(telemetrySources),
		len(svc.providerByID),
		memLimit>>20,
	)

	var routineListener net.Listener
	if addr := strings.TrimSpace(cfg.RoutineListenAddr); addr != "" {
		routineListener, err = net.Listen("tcp", addr)
		if err != nil {
			_ = store.Close()
			return nil, fmt.Errorf("listen routine report endpoint: %w", err)
		}
	}
	if err := svc.startSocketServer(ctx); err != nil {
		if routineListener != nil {
			_ = routineListener.Close()
		}
		_ = store.Close()
		return nil, err
	}
	if routineListener != nil {
		svc.serveRoutineReports(ctx, routineListener)
	}

	go telemetry.RunWALCheckpointLoop(ctx, store.DB(), cfg.DBPath, func(key, level, msg string) {
		switch level {
		case "error", "warn":
			svc.warnf(key, "%s", msg)
		default:
			svc.infof(key, "%s", msg)
		}
	})
	svc.accountsCache().warm(ctx)
	go svc.runCollectLoop(ctx)
	go svc.runPollLoop(ctx)
	go svc.runReadModelCacheLoop(ctx)
	go svc.runWatchLoop(ctx)
	go svc.runSpoolMaintenanceLoop(ctx)
	go svc.runHookSpoolLoop(ctx)
	go svc.runRetentionLoop(ctx)
	go svc.runTelemetryPayloadMaintenanceLoop(ctx)

	if svc.exp != nil {
		go svc.exp.Start(ctx)
	}

	return svc, nil
}

func (s *Service) Close() error {
	if s == nil || s.store == nil {
		return nil
	}
	return s.store.Close()
}

// --- Ingest helpers ---

func (s *Service) ingestQuotaSnapshots(ctx context.Context, snapshots map[string]core.UsageSnapshot) error {
	if s == nil || s.quotaIngest == nil {
		return fmt.Errorf("quota ingestor unavailable")
	}
	// Persist a durable numeric balance series alongside the limit_snapshot
	// events so windowed spend can be derived from deltas later. Best-effort:
	// a recording failure must not abort quota ingestion.
	s.recordBalanceObservations(ctx, snapshots)
	return s.quotaIngest.Ingest(ctx, snapshots)
}

// recordBalanceObservations walks each snapshot's money metrics, classifies
// them via the provider's declared CreditMetrics (falling back to Window-based
// inference), and appends a row per metric to the balance observation series.
func (s *Service) recordBalanceObservations(ctx context.Context, snapshots map[string]core.UsageSnapshot) {
	if s.store == nil {
		return
	}
	for _, snap := range snapshots {
		provider, ok := s.providerByID[snap.ProviderID]
		if !ok {
			continue
		}
		spec := provider.Spec()
		var obs []telemetry.BalanceObservation
		for key, met := range snap.Metrics {
			_, declared := spec.CreditMetrics[key]
			if !telemetry.ShouldRecordBalanceMetric(key, met.Unit, declared) {
				continue
			}
			sem, ok := spec.InferBalanceSemantics(key, met.Window)
			if !ok || sem == core.BalanceLimit {
				continue
			}
			// Require the field the semantics depend on.
			if sem == core.BalanceCumulative && met.Used == nil {
				continue
			}
			if sem == core.BalancePoint && met.Remaining == nil {
				continue
			}
			obs = append(obs, telemetry.BalanceObservation{
				MetricKey:  key,
				ObservedAt: snap.Timestamp,
				Used:       met.Used,
				Limit:      met.Limit,
				Remaining:  met.Remaining,
				Unit:       met.Unit,
				Semantics:  string(sem),
			})
		}
		if len(obs) == 0 {
			continue
		}
		if err := s.store.RecordBalanceObservations(ctx, snap.ProviderID, snap.AccountID, obs); err != nil {
			if s.shouldLog("balance_obs_warning", 30*time.Second) {
				s.warnf("balance_obs_warning", "provider=%s error=%v", snap.ProviderID, err)
			}
		}
	}
}

func (s *Service) ingestBatch(ctx context.Context, reqs []telemetry.IngestRequest) (ingestTally, []telemetry.IngestRequest) {
	var tally ingestTally
	if len(reqs) == 0 {
		return tally, nil
	}
	if s == nil || s.store == nil {
		tally.processed = len(reqs)
		tally.failed = len(reqs)
		return tally, reqs
	}
	// Local-file sources re-read their whole history on every restart. Drop
	// events that retention would delete straight away and whose day is
	// already in the daily rollup, instead of inserting and re-pruning them.
	if horizon, err := s.store.LocalIngestHorizon(ctx, s.retentionDays()); err == nil {
		var dropped int
		reqs, dropped = telemetry.DropExpiredLocalEvents(reqs, horizon)
		tally.processed += dropped
		tally.deduped += dropped
	}

	var retries []telemetry.IngestRequest
	for i, outcome := range s.store.IngestBatch(ctx, reqs) {
		tally.processed++
		if outcome.Err != nil {
			tally.failed++
			retries = append(retries, reqs[i])
			continue
		}
		if outcome.Result.Deduped {
			tally.deduped++
			if outcome.Result.Updated {
				tally.updated++
			}
		} else {
			tally.ingested++
		}
	}
	return tally, retries
}

// retentionDays is the configured hot window, defaulting to 30 days when the
// config is unreadable or unset (matching pruneOldData).
func (s *Service) retentionDays() int {
	cfg, err := s.accountsCache().currentConfig()
	if err != nil || cfg.Data.RetentionDays <= 0 {
		return 30
	}
	return cfg.Data.RetentionDays
}

func (s *Service) flushBacklog(ctx context.Context, retryReqs []telemetry.IngestRequest, limit int) (telemetry.FlushResult, int, []string) {
	var warnings []string
	enqueued := 0

	s.spoolMu.Lock()
	if len(retryReqs) > 0 {
		n, err := s.pipeline.EnqueueRequests(retryReqs)
		enqueued = n
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("retry enqueue: %v", err))
		}
	}
	if limit == 0 {
		s.spoolMu.Unlock()
		return telemetry.FlushResult{}, enqueued, warnings
	}

	flush, flushWarnings := FlushInBatches(ctx, s.pipeline, limit)
	s.spoolMu.Unlock()

	return flush, enqueued, append(warnings, flushWarnings...)
}

// --- HTTP server ---

func (s *Service) startSocketServer(ctx context.Context) error {
	if strings.TrimSpace(s.cfg.SocketPath) == "" {
		return fmt.Errorf("telemetry daemon socket path is empty")
	}
	if err := os.MkdirAll(filepath.Dir(s.cfg.SocketPath), 0o755); err != nil {
		return fmt.Errorf("create telemetry daemon socket dir: %w", err)
	}
	// Hold the instance lock across probe, stale-socket removal and bind.
	// Without it two daemons starting together could both pass the probe,
	// and the second one's remove+bind would orphan the first one's socket,
	// leaving it running but unreachable.
	releaseLock, err := acquireInstanceLock(InstanceLockPath(s.cfg.SocketPath))
	if err != nil {
		if errors.Is(err, errInstanceLocked) {
			return fmt.Errorf("telemetry daemon already running on socket %s: %w", s.cfg.SocketPath, err)
		}
		return err
	}
	if err := EnsureSocketPathAvailable(s.cfg.SocketPath); err != nil {
		releaseLock()
		return err
	}

	listener, err := net.Listen("unix", s.cfg.SocketPath)
	if err != nil {
		releaseLock()
		return fmt.Errorf("listen telemetry daemon socket: %w", err)
	}
	_ = os.Chmod(s.cfg.SocketPath, 0o660)
	s.infof("socket_listening", "path=%s", s.cfg.SocketPath)

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc("/v1/hook/", s.handleHook)
	mux.HandleFunc("/v1/read-model", s.handleReadModel)

	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 2 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       20 * time.Second,
	}

	go func() {
		<-ctx.Done()
		s.infof("socket_shutdown", "reason=context_done")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
		_ = listener.Close()
		_ = os.Remove(s.cfg.SocketPath)
		releaseLock()
	}()
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.warnf("socket_server_error", "error=%v", err)
		}
	}()

	return nil
}

func (s *Service) serveRoutineReports(ctx context.Context, listener net.Listener) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/routines/claude-code/report", s.handleRoutineReport)
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 2 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second}
	s.infof("routine_report_listening", "addr=%s", listener.Addr())
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
		_ = listener.Close()
	}()
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.warnf("routine_report_server_error", "error=%v", err)
		}
	}()
}

// InstanceLockPath is the flock file that makes the daemon a single instance
// per socket. It sits next to the socket and outlives it on purpose: only the
// flock matters, never the file's existence.
func InstanceLockPath(socketPath string) string {
	return strings.TrimSpace(socketPath) + ".lock"
}

func EnsureSocketPathAvailable(socketPath string) error {
	socketPath = strings.TrimSpace(socketPath)
	if socketPath == "" {
		return fmt.Errorf("socket path is empty")
	}

	info, err := os.Stat(socketPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("stat socket path %s: %w", socketPath, err)
	}

	if !socketFileLooksLikeSocket(info) {
		return fmt.Errorf("socket path %s already exists and is not a socket", socketPath)
	}

	dialCtx, cancel := context.WithTimeout(context.Background(), 450*time.Millisecond)
	defer cancel()
	dialer := net.Dialer{Timeout: 450 * time.Millisecond}
	conn, dialErr := dialer.DialContext(dialCtx, "unix", socketPath)
	if dialErr == nil {
		_ = conn.Close()
		if owner := SocketOwnerSummary(socketPath); strings.TrimSpace(owner) != "" {
			return fmt.Errorf("telemetry daemon already running on socket %s\nsocket_owner:\n%s", socketPath, owner)
		}
		return fmt.Errorf("telemetry daemon already running on socket %s", socketPath)
	}

	if err := os.Remove(socketPath); err != nil {
		return fmt.Errorf("remove stale daemon socket %s: %w", socketPath, err)
	}
	return nil
}

// --- Helpers ---

func providersByID() map[string]core.UsageProvider {
	out := make(map[string]core.UsageProvider)
	for _, provider := range providers.AllProviders() {
		out[provider.ID()] = provider
	}
	return out
}

func FlushInBatches(ctx context.Context, pipeline *telemetry.Pipeline, maxTotal int) (telemetry.FlushResult, []string) {
	var (
		accum    telemetry.FlushResult
		warnings []string
	)

	remaining := maxTotal
	for {
		batchLimit := 10000
		if maxTotal > 0 {
			if remaining <= 0 {
				break
			}
			if remaining < batchLimit {
				batchLimit = remaining
			}
		}

		batch, err := pipeline.Flush(ctx, batchLimit)
		accum.Processed += batch.Processed
		accum.Ingested += batch.Ingested
		accum.Updated += batch.Updated
		accum.Deduped += batch.Deduped
		accum.Failed += batch.Failed

		if err != nil {
			warnings = append(warnings, err.Error())
		}
		if maxTotal > 0 {
			remaining -= batch.Processed
		}

		if batch.Processed == 0 || (batch.Ingested == 0 && batch.Deduped == 0) {
			break
		}
	}

	return accum, warnings
}
