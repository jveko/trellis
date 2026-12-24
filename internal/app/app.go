// Package app wires providers, aggregation, caching, research, health, auth,
// telemetry, HTTP handlers, and the MCP server into a runnable Trellis instance.
package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jveko/trellis/internal/admin"
	"github.com/jveko/trellis/internal/config"
	"github.com/jveko/trellis/internal/extract"
	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/httpapi"
	"github.com/jveko/trellis/internal/keypool"
	trellismcp "github.com/jveko/trellis/internal/mcp"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/provider/arxiv"
	"github.com/jveko/trellis/internal/provider/epochal"
	"github.com/jveko/trellis/internal/provider/exa"
	"github.com/jveko/trellis/internal/provider/firecrawl"
	"github.com/jveko/trellis/internal/provider/jina"
	"github.com/jveko/trellis/internal/provider/native"
	"github.com/jveko/trellis/internal/provider/parallel"
	"github.com/jveko/trellis/internal/provider/tavily"
	"github.com/jveko/trellis/internal/provider/you"
	"github.com/jveko/trellis/internal/research"
	"github.com/jveko/trellis/internal/search"
	"github.com/jveko/trellis/internal/store"
	"github.com/jveko/trellis/internal/telemetry"
	"github.com/jveko/trellis/internal/tokenauth"
)

type providerEntry struct {
	name    string
	search  bool
	extract bool
	mapCap  bool
	status  provider.StatusProvider
}

// App holds the wired Trellis service.
type App struct {
	handler      http.Handler
	mcpCache     *mcpServerCache
	healthFn     func(context.Context) []provider.HealthStatus
	searchOrder  []string
	extractOrder []string
	mapOrder     []string
	configured   func(string) bool
	store        *store.Store
	telemetry    *telemetry.Logger
	tracker      *health.Tracker
	breakers     map[string]*health.CircuitBreaker
	logger       *slog.Logger
	retention    time.Duration
	maxLogRows   int
	stopFlusher  chan struct{}
	flusherDone  chan struct{}
	closeOnce    sync.Once
	closeErr     error
}

// New opens the SQLite store, restores persisted provider/key/token state,
// seeds env keys, and wires the service.
func New(cfg config.Config, version string, logger *slog.Logger) (*App, error) {
	if logger == nil {
		logger = slog.Default()
	}
	for _, warning := range cfg.Warnings {
		logger.Warn(warning)
	}
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}
	success := false
	defer func() {
		if !success {
			_ = st.Close()
		}
	}()

	reconciled, err := st.ReconcileEnvAdminToken(cfg.AdminToken)
	if err != nil {
		return nil, fmt.Errorf("reconcile env admin token: %w", err)
	}
	if reconciled.Created || reconciled.Updated || reconciled.Disabled > 0 {
		logger.Info("reconciled environment admin token",
			"created", reconciled.Created, "updated", reconciled.Updated, "disabled", reconciled.Disabled)
	}

	if deleted, err := st.PruneRequestLogs(cfg.RequestLogRetention, cfg.RequestLogMaxRows); err != nil {
		logger.Warn("prune request log failed", "error", err)
	} else if deleted > 0 {
		logger.Debug("pruned request log", "rows", deleted)
	}

	persisted := make(map[string]store.ProviderState)
	if rows, err := st.LoadProviderStates(); err != nil {
		logger.Warn("load provider state failed", "error", err)
	} else {
		for _, row := range rows {
			persisted[row.Provider] = row
		}
	}

	tracker := health.NewTracker()
	healthSnapshot := make(map[string]health.TrackerEntry, len(persisted))
	for name, row := range persisted {
		if row.HealthJSON == "" {
			continue
		}
		var entry health.TrackerEntry
		if err := json.Unmarshal([]byte(row.HealthJSON), &entry); err != nil {
			logger.Warn("discard corrupt provider health state", "provider", name, "error", err)
		} else {
			healthSnapshot[name] = entry
		}
	}
	tracker.Restore(healthSnapshot)

	breakers := make(map[string]*health.CircuitBreaker, 24)
	breakerFor := func(name string) *health.CircuitBreaker {
		if b, ok := breakers[name]; ok {
			return b
		}
		b := health.NewCircuitBreaker()
		if row, ok := persisted[name]; ok && row.BreakerJSON != "" {
			var snap health.BreakerSnapshot
			if err := json.Unmarshal([]byte(row.BreakerJSON), &snap); err != nil {
				logger.Warn("discard corrupt provider breaker state", "provider", name, "error", err)
			} else {
				b.Restore(snap)
			}
		}
		breakers[name] = b
		return b
	}

	client := provider.NewHTTPClient()
	registryInfos := provider.Registry()
	entries := make([]providerEntry, 0, len(registryInfos))
	for _, info := range registryInfos {
		entries = append(entries, providerEntry{
			name:    info.Name,
			search:  info.Search,
			extract: info.Extract,
			mapCap:  info.Map,
		})
	}
	entry := func(name string) *providerEntry {
		for i := range entries {
			if entries[i].name == name {
				return &entries[i]
			}
		}
		return nil
	}

	var manager *admin.Manager
	pools := make(map[string]*keypool.Pool, len(provider.KeyedProviders()))
	preparePool := func(name string, envKeys []string) (*keypool.Pool, error) {
		if _, err := st.ImportKeys(name, envKeys); err != nil {
			return nil, fmt.Errorf("import %s keys: %w", name, err)
		}
		records, err := st.ListKeys(name)
		if err != nil {
			return nil, fmt.Errorf("load %s keys: %w", name, err)
		}
		active := make([]keypool.Key, 0, len(records))
		for _, record := range records {
			if !record.Active {
				continue
			}
			fails := record.FailureCount
			if fails < 0 {
				fails = 0
			}
			active = append(active, keypool.Key{
				ID:            record.ID,
				Value:         record.Key,
				Fails:         uint32(fails),
				CooldownUntil: record.CooldownUntil,
			})
		}
		pool := keypool.NewWithOptions(active, keypool.Options{
			ReenableAfter: cfg.KeyReenableAfter,
			OnChange: func(handle int, _ int64, _ string, _ uint32, _ time.Time) {
				if manager != nil {
					manager.PersistKeyState(name, handle)
				}
			},
		})
		pools[name] = pool
		return pool, nil
	}

	searchProviders := make([]provider.SearchProvider, 0, len(provider.SearchPriority()))
	var tavilyExtract, firecrawlExtract, exaExtract, epochalExtract, parallelExtract, youExtract, jinaExtract provider.ExtractProvider

	tavilyPool, err := preparePool("tavily", cfg.Tavily.APIKeys)
	if err != nil {
		return nil, err
	}
	tavilyProvider := tavily.New(tavily.Config{
		BaseURL:       cfg.Tavily.BaseURL,
		Client:        client,
		ReenableAfter: cfg.KeyReenableAfter,
		Keys:          tavilyPool,
		Breaker:       breakerFor("tavily"),
		Logger:        logger,
	})
	searchProviders = append(searchProviders, tavilyProvider)
	tavilyExtract = tavilyProvider
	entry("tavily").status = tavilyProvider

	firecrawlPool, err := preparePool("firecrawl", cfg.Firecrawl.APIKeys)
	if err != nil {
		return nil, err
	}
	firecrawlProvider := firecrawl.New(firecrawl.Config{
		BaseURL:       cfg.Firecrawl.BaseURL,
		Client:        client,
		ReenableAfter: cfg.KeyReenableAfter,
		Keys:          firecrawlPool,
		Breaker:       breakerFor("firecrawl"),
		Logger:        logger,
	})
	searchProviders = append(searchProviders, firecrawlProvider)
	firecrawlExtract = firecrawlProvider
	entry("firecrawl").status = firecrawlProvider

	exaPool, err := preparePool("exa", cfg.Exa.APIKeys)
	if err != nil {
		return nil, err
	}
	exaProvider := exa.New(exa.Config{
		BaseURL:       cfg.Exa.BaseURL,
		Client:        client,
		ReenableAfter: cfg.KeyReenableAfter,
		Keys:          exaPool,
		Breaker:       breakerFor("exa"),
		Logger:        logger,
	})
	searchProviders = append(searchProviders, exaProvider)
	exaExtract = exaProvider
	entry("exa").status = exaProvider

	epochalPool, err := preparePool("epochal", cfg.Epochal.APIKeys)
	if err != nil {
		return nil, err
	}
	epochalProvider := epochal.New(epochal.Config{
		BaseURL:       cfg.Epochal.BaseURL,
		Client:        client,
		ReenableAfter: cfg.KeyReenableAfter,
		Keys:          epochalPool,
		Breaker:       breakerFor("epochal"),
		Logger:        logger,
	})
	searchProviders = append(searchProviders, epochalProvider)
	epochalExtract = epochalProvider
	entry("epochal").status = epochalProvider

	parallelPool, err := preparePool("parallel", cfg.Parallel.APIKeys)
	if err != nil {
		return nil, err
	}
	parallelProvider := parallel.New(parallel.Config{
		BaseURL:       cfg.Parallel.BaseURL,
		Client:        client,
		ReenableAfter: cfg.KeyReenableAfter,
		Keys:          parallelPool,
		Breaker:       breakerFor("parallel"),
		Logger:        logger,
	})
	searchProviders = append(searchProviders, parallelProvider)
	parallelExtract = parallelProvider
	entry("parallel").status = parallelProvider

	youPool, err := preparePool("you", cfg.You.APIKeys)
	if err != nil {
		return nil, err
	}
	youProvider := you.New(you.Config{
		BaseURL:       cfg.You.BaseURL,
		Client:        client,
		ReenableAfter: cfg.KeyReenableAfter,
		Keys:          youPool,
		Breaker:       breakerFor("you"),
		Logger:        logger,
	})
	searchProviders = append(searchProviders, youProvider)
	youExtract = youProvider
	entry("you").status = youProvider

	if cfg.ArxivEnabled {
		p := arxiv.New(arxiv.Config{
			BaseURL: cfg.Arxiv.BaseURL,
			Client:  client,
			Breaker: breakerFor("arxiv"),
		})
		searchProviders = append(searchProviders, p)
		entry("arxiv").status = p
	}

	jinaPool, err := preparePool("jina", cfg.Jina.APIKeys)
	if err != nil {
		return nil, err
	}
	jinaProvider := jina.New(jina.Config{
		BaseURL:       cfg.Jina.BaseURL,
		Client:        client,
		ReenableAfter: cfg.KeyReenableAfter,
		Keys:          jinaPool,
		Breaker:       breakerFor("jina"),
		Logger:        logger,
		Keyless:       cfg.JinaKeyless,
	})
	jinaExtract = jinaProvider
	entry("jina").status = jinaProvider

	nativeProvider := native.New(native.Config{
		AllowPrivateIPs: cfg.AllowPrivateIPs,
		AllowedDomains:  cfg.NativeAllowedDomains,
		Breaker:         breakerFor("native"),
	})
	entry("native").status = nativeProvider

	authGuard := tokenauth.NewGuard(st, cfg.RequireAuth, cfg.TokenRPMLimit, cfg.TokenDailyLimit)

	keyed := provider.KeyedProviders()
	envVars := make(map[string][]string, len(keyed))
	for _, name := range keyed {
		info, ok := provider.ProviderInfoByName(name)
		if !ok {
			continue
		}
		env := strings.ToUpper(strings.TrimSpace(info.Env))
		if env == "" {
			envVars[name] = []string{}
			continue
		}
		envVars[name] = []string{
			"TRELLIS_" + env + "_API_KEY",
			"TRELLIS_" + env + "_API_KEYS",
		}
	}
	envKeys := map[string][]string{
		"tavily":    cfg.Tavily.APIKeys,
		"firecrawl": cfg.Firecrawl.APIKeys,
		"exa":       cfg.Exa.APIKeys,
		"epochal":   cfg.Epochal.APIKeys,
		"parallel":  cfg.Parallel.APIKeys,
		"you":       cfg.You.APIKeys,
		"jina":      cfg.Jina.APIKeys,
	}
	manager, err = admin.New(admin.Options{
		Store:          st,
		Guard:          authGuard,
		Logger:         logger,
		KeyedProviders: keyed,
		EnvVars:        envVars,
		EnvKeys:        envKeys,
		Pools:          pools,
		DefaultRPM:     cfg.TokenRPMLimit,
		DefaultDaily:   cfg.TokenDailyLimit,
	})
	if err != nil {
		return nil, fmt.Errorf("admin manager: %w", err)
	}

	configured := func(name string) bool {
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "native":
			return true
		case "arxiv":
			return cfg.ArxivEnabled
		case "jina":
			return cfg.JinaKeyless || manager.HasKeys("jina")
		default:
			return manager.HasKeys(name)
		}
	}
	keysNeeded := func(name string) bool {
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "native", "arxiv":
			return false
		case "jina":
			return !cfg.JinaKeyless || pools["jina"].Len() > 0
		default:
			return true
		}
	}
	// available reports whether a provider can currently serve requests:
	// configured and, for keyed providers, with at least one active key. MCP
	// provider sets use it so disabled keys remove a provider from schemas on
	// the next request; health keeps reporting configured providers separately.
	available := func(name string) bool {
		if !configured(name) {
			return false
		}
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "native", "arxiv":
			return true
		case "jina":
			return cfg.JinaKeyless || (pools["jina"] != nil && pools["jina"].Len() > 0)
		default:
			pool := pools[strings.ToLower(strings.TrimSpace(name))]
			return pool != nil && pool.Len() > 0
		}
	}

	allExtractors := []provider.ExtractProvider{
		firecrawlExtract, parallelExtract, youExtract, exaExtract, epochalExtract, tavilyExtract, jinaExtract,
	}
	extractByName := make(map[string]provider.ExtractProvider, len(allExtractors)+1)
	for _, p := range allExtractors {
		extractByName[strings.ToLower(p.Name())] = p
	}
	effectiveExtractPriority := cfg.ExtractPriority
	if len(effectiveExtractPriority) == 0 {
		effectiveExtractPriority = provider.ExtractPriority()
	}
	extractProviders := make([]provider.ExtractProvider, 0, len(extractByName)+1)
	extractSeen := make(map[string]struct{}, len(extractByName))
	for _, name := range effectiveExtractPriority {
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" || name == "native" {
			continue
		}
		if p, ok := extractByName[name]; ok {
			if _, dup := extractSeen[name]; !dup {
				extractProviders = append(extractProviders, p)
				extractSeen[name] = struct{}{}
			}
		}
	}
	for _, p := range allExtractors {
		name := strings.ToLower(p.Name())
		if _, used := extractSeen[name]; used || !configured(name) {
			continue
		}
		logger.Warn("TRELLIS_EXTRACT_PRIORITY omits configured extractor; it will not be used", "provider", name)
	}
	// Native is a keyless last-resort fallback after configured paid
	// extractors; it never preempts a configured extractor.
	extractProviders = append(extractProviders, nativeProvider)

	configuredSearch := 0
	for _, p := range searchProviders {
		if configured(p.Name()) {
			configuredSearch++
		}
	}
	if configuredSearch == 0 {
		logger.Warn("no search providers configured; set a provider API key (TRELLIS_<NAME>_API_KEY) or enable the keyless provider (TRELLIS_ARXIV_ENABLED) to enable search")
	}

	healthFn := func(context.Context) []provider.HealthStatus {
		statuses := make([]provider.HealthStatus, 0, len(entries))
		for i := range entries {
			e := &entries[i]
			isConfigured := configured(e.name)
			status := provider.HealthStatus{
				Name:       e.name,
				Configured: isConfigured,
				Search:     e.search,
				Extract:    e.extract,
				Map:        e.mapCap,
			}
			if !isConfigured {
				status.Status = provider.HealthNotConfigured
				statuses = append(statuses, status)
				continue
			}
			needsKeys := keysNeeded(e.name)
			status.HealthScore = tracker.Score(e.name)
			if e.status != nil {
				status.CircuitState = e.status.CircuitState()
				if needsKeys {
					status.AvailableKeys = e.status.AvailableKeys()
				}
			}
			details := tracker.Details(e.name)
			status.LastError = sanitizeHealthLastError(details.LastError)
			status.LastErrorCode = details.LastErrorCode
			status.LastStatusCode = details.LastStatusCode
			status.TotalRequests = details.TotalRequests
			status.ErrorCount = details.ErrorCount
			status.RateLimitCount = details.RateLimitCount
			if !details.LastErrorAt.IsZero() {
				t := details.LastErrorAt
				status.LastErrorAt = &t
			}
			if !details.RateLimitedAt.IsZero() {
				t := details.RateLimitedAt
				status.RateLimitedAt = &t
			}
			if !details.QuotaExhaustedAt.IsZero() {
				t := details.QuotaExhaustedAt
				status.QuotaExhaustedAt = &t
			}
			status.Status = provider.HealthOK
			if needsKeys && status.AvailableKeys == 0 {
				status.Status = provider.HealthNoHealthyKeys
			}
			statuses = append(statuses, status)
		}
		return statuses
	}

	extractAgg := extract.NewAggregatorWithDefaults(extractProviders, cfg.ExtractTimeout, cfg.ExtractCacheTTL, cfg.CacheCapacity, cfg.ExtractMaxTotalChars)
	extractAgg.SetHealthTracker(tracker)
	extractAgg.SetLogger(logger)
	extractAgg.SetRetryBudget(cfg.RateLimitRetryBudget)
	extractAgg.SetConfigured(configured)
	extractAgg.SetAllowPrivateIPs(cfg.AllowPrivateIPs)
	// Map discovery is independent of the extract priority allowlist: every
	// configured map-capable extractor remains available to /v1/map and
	// trellis_map.
	mapByName := map[string]provider.ExtractProvider{
		"firecrawl": firecrawlExtract,
		"tavily":    tavilyExtract,
	}
	mapProviders := make([]provider.ExtractProvider, 0, 2)
	for _, name := range provider.MapProviders() {
		if p := mapByName[name]; p != nil {
			mapProviders = append(mapProviders, p)
		}
	}
	mapAgg := extract.NewAggregatorWithDefaults(mapProviders, cfg.ExtractTimeout, cfg.ExtractCacheTTL, cfg.CacheCapacity, cfg.ExtractMaxTotalChars)
	mapAgg.SetHealthTracker(tracker)
	mapAgg.SetLogger(logger)
	mapAgg.SetRetryBudget(cfg.RateLimitRetryBudget)
	mapAgg.SetConfigured(configured)
	mapAgg.SetAllowPrivateIPs(cfg.AllowPrivateIPs)
	effectivePriority := cfg.ProviderPriority
	if len(effectivePriority) == 0 {
		effectivePriority = provider.SearchPriority()
	}
	searchAgg := search.NewAggregator(searchProviders, search.Options{
		Timeout:       cfg.SearchTimeout,
		RetryBudget:   cfg.RateLimitRetryBudget,
		CacheTTL:      cfg.SearchCacheTTL,
		CacheCapacity: cfg.CacheCapacity,
		Health:        tracker,
		Extractor:     extractAgg,
		Weights:       cfg.ProviderWeights,
		Costs:         cfg.ProviderCosts,
		Priority:      effectivePriority,
		Logger:        logger,
	})
	searchAgg.SetConfigured(configured)

	cursorSecret := cfg.CursorSecret
	if cursorSecret == "" {
		var buf [32]byte
		if _, err := rand.Read(buf[:]); err != nil {
			return nil, fmt.Errorf("generate cursor secret: %w", err)
		}
		cursorSecret = hex.EncodeToString(buf[:])
	}
	researchAgg := research.NewAggregatorWithOptions(searchAgg, extractAgg, research.Options{
		PageSize:      cfg.ResearchPageSize,
		CursorSecret:  cursorSecret,
		CacheCapacity: cfg.CacheCapacity,
	})

	tel := telemetry.NewLogger(st, 250*time.Millisecond, logger)
	searchOrder := orderedProviderNames(searchProviders, effectivePriority)
	extractOrder := providerNames(extractProviders)
	mapOrder := providerNames(mapProviders)
	mcpCache := newMCPServerCache(trellismcp.Options{
		Version:    version,
		Searcher:   searchAgg,
		Extractor:  extractAgg,
		Researcher: researchAgg,
		Mapper:     mapAgg,
		Health:     healthFn,
		Telemetry:  tel,
		Costs:      cfg.ProviderCosts,
		Logger:     logger,
		Configured: configured,
	}, func() trellismcp.ProviderSets {
		return trellismcp.ProviderSets{
			Search:  configuredProviderNames(searchOrder, available),
			Extract: configuredProviderNames(extractOrder, available),
			Map:     configuredProviderNames(mapOrder, available),
		}
	})
	mcpHandler := http.NewCrossOriginProtection().Handler(trellismcp.WrapHTTPHandler(sdk.NewStreamableHTTPHandler(
		func(*http.Request) *sdk.Server { return mcpCache.get() },
		&sdk.StreamableHTTPOptions{
			Stateless:                    true,
			JSONResponse:                 true,
			PropagateRequestCancellation: true,
			MaxRequestBodyBytes:          cfg.MaxBodyBytes,
		},
	), cfg.MaxBodyBytes))

	handler := httpapi.New(httpapi.Options{
		Searcher:       searchAgg,
		Extractor:      extractAgg,
		Researcher:     researchAgg,
		Mapper:         mapAgg,
		Admin:          manager,
		RequestLogs:    st,
		MCPHandler:     mcpHandler,
		Health:         healthFn,
		Auth:           authGuard,
		Telemetry:      tel,
		Costs:          cfg.ProviderCosts,
		RouteExplainer: searchAgg,
		MaxBodyBytes:   cfg.MaxBodyBytes,
		Logger:         logger,
	})

	application := &App{
		handler:      handler,
		mcpCache:     mcpCache,
		healthFn:     healthFn,
		searchOrder:  searchOrder,
		extractOrder: extractOrder,
		mapOrder:     mapOrder,
		configured:   configured,
		store:        st,
		telemetry:    tel,
		tracker:      tracker,
		breakers:     breakers,
		logger:       logger,
		retention:    cfg.RequestLogRetention,
		maxLogRows:   cfg.RequestLogMaxRows,
		stopFlusher:  make(chan struct{}),
		flusherDone:  make(chan struct{}),
	}
	go application.flushLoop(cfg.StateFlushInterval)
	success = true
	return application, nil
}

const maxHealthLastErrorRunes = 240

// sanitizeHealthLastError removes provider-detail suffixes that may embed raw
// upstream HTML and bounds the remaining human-readable message.
func sanitizeHealthLastError(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if i := strings.Index(s, "(provider detail:"); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	var b strings.Builder
	inTag := false
	for _, r := range s {
		switch {
		case r == '<':
			inTag = true
		case r == '>' && inTag:
			inTag = false
		case !inTag:
			b.WriteRune(r)
		}
	}
	s = strings.Join(strings.Fields(b.String()), " ")
	runes := []rune(s)
	if len(runes) > maxHealthLastErrorRunes {
		return string(runes[:maxHealthLastErrorRunes-1]) + "…"
	}
	return s
}

func (a *App) flushLoop(interval time.Duration) {
	defer close(a.flusherDone)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	lastPrune := time.Now()
	for {
		select {
		case <-a.stopFlusher:
			return
		case <-ticker.C:
			if err := a.FlushState(); err != nil {
				a.logger.Warn("persist provider state failed", "error", err)
			}
			if time.Since(lastPrune) >= time.Hour {
				if _, err := a.store.PruneRequestLogs(a.retention, a.maxLogRows); err != nil {
					a.logger.Warn("prune request log failed", "error", err)
				}
				lastPrune = time.Now()
			}
		}
	}
}

// FlushState persists health tracker and circuit breaker snapshots to SQLite.
func (a *App) FlushState() error {
	if a == nil || a.store == nil {
		return nil
	}
	healthSnap := a.tracker.Snapshot()
	states := make([]store.ProviderState, 0, len(a.breakers))
	for name, breaker := range a.breakers {
		entry, ok := healthSnap[name]
		if !ok {
			entry = health.TrackerEntry{}
		}
		healthJSON, err := json.Marshal(entry)
		if err != nil {
			return fmt.Errorf("marshal health state for %s: %w", name, err)
		}
		breakerJSON, err := json.Marshal(breaker.Snapshot())
		if err != nil {
			return fmt.Errorf("marshal breaker state for %s: %w", name, err)
		}
		states = append(states, store.ProviderState{
			Provider:    name,
			HealthJSON:  string(healthJSON),
			BreakerJSON: string(breakerJSON),
			UpdatedAt:   time.Now(),
		})
	}
	if err := a.store.SaveProviderStates(states); err != nil {
		return err
	}
	return nil
}

// Close stops background flushers, persists state, flushes telemetry, and
// closes the SQLite store.
func (a *App) Close() error {
	if a == nil {
		return nil
	}
	a.closeOnce.Do(func() {
		if a.stopFlusher != nil {
			close(a.stopFlusher)
			<-a.flusherDone
		}
		var errs []error
		if err := a.FlushState(); err != nil {
			errs = append(errs, err)
		}
		if a.telemetry != nil {
			if err := a.telemetry.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		if a.store != nil {
			if err := a.store.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		a.closeErr = errors.Join(errs...)
	})
	return a.closeErr
}

// Handler returns the combined REST + MCP HTTP handler.
func (a *App) Handler() http.Handler { return a.handler }

// MCPServer returns the MCP server for non-HTTP transports, rebuilt when the
// effective configured provider sets change.
func (a *App) MCPServer() *sdk.Server {
	if a.mcpCache == nil {
		return nil
	}
	return a.mcpCache.get()
}

// RunMCPStdio serves MCP over stdin/stdout until ctx is cancelled or the
// transport closes. The server is fixed at start; configuration changes
// require a restart.
func (a *App) RunMCPStdio(ctx context.Context) error {
	server := a.MCPServer()
	if server == nil {
		return errors.New("mcp server not configured")
	}
	return server.Run(ctx, &sdk.StdioTransport{})
}

// Health returns public provider statuses (never API keys).
func (a *App) Health(ctx context.Context) []provider.HealthStatus {
	return a.healthFn(ctx)
}

// SearchProviderNames lists configured search providers in query order.
func (a *App) SearchProviderNames() []string { return a.configuredNames(a.searchOrder) }

// ExtractProviderNames lists configured extract providers in fallback order.
func (a *App) ExtractProviderNames() []string { return a.configuredNames(a.extractOrder) }

func (a *App) configuredNames(order []string) []string {
	return configuredProviderNames(order, a.configured)
}

func configuredProviderNames(order []string, configured func(string) bool) []string {
	names := make([]string, 0, len(order))
	for _, name := range order {
		if configured == nil || configured(name) {
			names = append(names, name)
		}
	}
	return names
}

func providerNames[T interface{ Name() string }](items []T) []string {
	names := make([]string, len(items))
	for i, item := range items {
		names[i] = item.Name()
	}
	return names
}

// orderedProviderNames returns configured provider names in query priority
// order, preserving construction order for any provider not named in priority.
func orderedProviderNames[T interface{ Name() string }](items []T, priority []string) []string {
	names := make([]string, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, want := range priority {
		want = strings.ToLower(strings.TrimSpace(want))
		for _, item := range items {
			name := item.Name()
			key := strings.ToLower(name)
			if key != want {
				continue
			}
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			names = append(names, name)
		}
	}
	for _, item := range items {
		name := item.Name()
		key := strings.ToLower(name)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		names = append(names, name)
	}
	return names
}
