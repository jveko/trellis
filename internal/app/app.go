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

	"github.com/jveko/trellis/internal/config"
	"github.com/jveko/trellis/internal/extract"
	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/httpapi"
	"github.com/jveko/trellis/internal/keypool"
	trellismcp "github.com/jveko/trellis/internal/mcp"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/provider/apify"
	"github.com/jveko/trellis/internal/provider/arxiv"
	"github.com/jveko/trellis/internal/provider/brave"
	"github.com/jveko/trellis/internal/provider/brightdata"
	"github.com/jveko/trellis/internal/provider/epochal"
	"github.com/jveko/trellis/internal/provider/exa"
	"github.com/jveko/trellis/internal/provider/firecrawl"
	"github.com/jveko/trellis/internal/provider/jina"
	"github.com/jveko/trellis/internal/provider/kagi"
	"github.com/jveko/trellis/internal/provider/linkup"
	"github.com/jveko/trellis/internal/provider/native"
	"github.com/jveko/trellis/internal/provider/newapi"
	"github.com/jveko/trellis/internal/provider/nimble"
	"github.com/jveko/trellis/internal/provider/parallel"
	"github.com/jveko/trellis/internal/provider/perplexity"
	"github.com/jveko/trellis/internal/provider/pubmed"
	"github.com/jveko/trellis/internal/provider/searxng"
	"github.com/jveko/trellis/internal/provider/semanticscholar"
	"github.com/jveko/trellis/internal/provider/serpapi"
	"github.com/jveko/trellis/internal/provider/serper"
	"github.com/jveko/trellis/internal/provider/tavily"
	"github.com/jveko/trellis/internal/provider/xai"
	"github.com/jveko/trellis/internal/provider/you"
	"github.com/jveko/trellis/internal/research"
	"github.com/jveko/trellis/internal/search"
	"github.com/jveko/trellis/internal/store"
	"github.com/jveko/trellis/internal/telemetry"
	"github.com/jveko/trellis/internal/tokenauth"
)

type providerEntry struct {
	name       string
	search     bool
	extract    bool
	configured bool
	keysNeeded bool
	status     provider.StatusProvider
}

// App holds the wired Trellis service.
type App struct {
	handler      http.Handler
	mcpServer    *sdk.Server
	healthFn     func(context.Context) []provider.HealthStatus
	searchNames  []string
	extractNames []string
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
		if err := json.Unmarshal([]byte(row.HealthJSON), &entry); err == nil {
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
			if err := json.Unmarshal([]byte(row.BreakerJSON), &snap); err == nil {
				b.Restore(snap)
			}
		}
		breakers[name] = b
		return b
	}

	client := provider.NewHTTPClient()
	entries := []providerEntry{
		{name: "tavily", search: true, extract: true, keysNeeded: true},
		{name: "firecrawl", search: true, extract: true, keysNeeded: true},
		{name: "exa", search: true, extract: true, keysNeeded: true},
		{name: "epochal", search: true, extract: true, keysNeeded: true},
		{name: "xai", search: true, extract: false, keysNeeded: true},
		{name: "brave", search: true, extract: false, keysNeeded: true},
		{name: "parallel", search: true, extract: true, keysNeeded: true},
		{name: "perplexity", search: true, extract: true, keysNeeded: true},
		{name: "you", search: true, extract: true, keysNeeded: true},
		{name: "linkup", search: true, extract: true, keysNeeded: true},
		{name: "kagi", search: true, extract: true, keysNeeded: true},
		{name: "serper", search: true, extract: false, keysNeeded: true},
		{name: "serpapi", search: true, extract: false, keysNeeded: true},
		{name: "searxng", search: true, extract: false, keysNeeded: false},
		{name: "arxiv", search: true, extract: false, keysNeeded: false},
		{name: "semantic_scholar", search: true, extract: false, keysNeeded: true},
		{name: "pubmed", search: true, extract: false, keysNeeded: false},
		{name: "jina", search: false, extract: true, keysNeeded: false},
		{name: "nimble", search: false, extract: true, keysNeeded: true},
		{name: "brightdata", search: false, extract: true, keysNeeded: true},
		{name: "apify", search: false, extract: true, keysNeeded: true},
		{name: "newapi", search: false, extract: false, keysNeeded: true},
		{name: "native", search: false, extract: true, configured: true, keysNeeded: false},
	}
	entry := func(name string) *providerEntry {
		for i := range entries {
			if entries[i].name == name {
				return &entries[i]
			}
		}
		return nil
	}

	preparePool := func(name string, envKeys []string) (*keypool.Pool, bool, error) {
		if _, err := st.ImportKeys(name, envKeys); err != nil {
			return nil, false, fmt.Errorf("import %s keys: %w", name, err)
		}
		records, err := st.ListKeys(name)
		if err != nil {
			return nil, false, fmt.Errorf("load %s keys: %w", name, err)
		}
		if len(records) == 0 {
			return nil, false, nil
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
				Value:         record.Key,
				Fails:         uint32(fails),
				CooldownUntil: record.CooldownUntil,
			})
		}
		pool := keypool.NewWithOptions(active, keypool.Options{
			ReenableAfter: cfg.KeyReenableAfter,
			OnChange: func(key string, fails uint32, cooldownUntil time.Time) {
				if err := st.UpdateKeyState(name, key, int(fails), cooldownUntil); err != nil {
					logger.Warn("persist key state failed", "provider", name, "error", err)
				}
			},
		})
		return pool, true, nil
	}

	searchProviders := make([]provider.SearchProvider, 0, 21)
	var tavilyExtract, firecrawlExtract, exaExtract, epochalExtract, parallelExtract, youExtract provider.ExtractProvider
	var perplexityExtract, linkupExtract, kagiExtract, jinaExtract, nimbleExtract, brightdataExtract, apifyExtract provider.ExtractProvider
	var xaiProvider *xai.Provider
	var newapiProvider *newapi.Provider

	pool, configured, err := preparePool("tavily", cfg.Tavily.APIKeys)
	if err != nil {
		return nil, err
	}
	if configured {
		p := tavily.New(tavily.Config{
			BaseURL:       cfg.Tavily.BaseURL,
			Client:        client,
			ReenableAfter: cfg.KeyReenableAfter,
			Keys:          pool,
			Breaker:       breakerFor("tavily"),
		})
		searchProviders = append(searchProviders, p)
		tavilyExtract = p
		e := entry("tavily")
		e.configured, e.status = true, p
	}

	pool, configured, err = preparePool("firecrawl", cfg.Firecrawl.APIKeys)
	if err != nil {
		return nil, err
	}
	if configured {
		p := firecrawl.New(firecrawl.Config{
			BaseURL:       cfg.Firecrawl.BaseURL,
			Client:        client,
			ReenableAfter: cfg.KeyReenableAfter,
			Keys:          pool,
			Breaker:       breakerFor("firecrawl"),
		})
		searchProviders = append(searchProviders, p)
		firecrawlExtract = p
		e := entry("firecrawl")
		e.configured, e.status = true, p
	}

	pool, configured, err = preparePool("exa", cfg.Exa.APIKeys)
	if err != nil {
		return nil, err
	}
	if configured {
		p := exa.New(exa.Config{
			BaseURL:       cfg.Exa.BaseURL,
			Client:        client,
			ReenableAfter: cfg.KeyReenableAfter,
			Keys:          pool,
			Breaker:       breakerFor("exa"),
		})
		searchProviders = append(searchProviders, p)
		exaExtract = p
		e := entry("exa")
		e.configured, e.status = true, p
	}

	pool, configured, err = preparePool("epochal", cfg.Epochal.APIKeys)
	if err != nil {
		return nil, err
	}
	if configured {
		p := epochal.New(epochal.Config{
			BaseURL:       cfg.Epochal.BaseURL,
			Client:        client,
			ReenableAfter: cfg.KeyReenableAfter,
			Keys:          pool,
			Breaker:       breakerFor("epochal"),
		})
		searchProviders = append(searchProviders, p)
		epochalExtract = p
		e := entry("epochal")
		e.configured, e.status = true, p
	}

	pool, configured, err = preparePool("xai", cfg.Xai.APIKeys)
	if err != nil {
		return nil, err
	}
	if configured {
		p := xai.New(xai.Config{
			BaseURL:       cfg.Xai.BaseURL,
			Client:        client,
			Model:         cfg.XaiModel,
			ReenableAfter: cfg.KeyReenableAfter,
			Keys:          pool,
			Breaker:       breakerFor("xai"),
		})
		xaiProvider = p
		searchProviders = append(searchProviders, p)
		e := entry("xai")
		e.configured, e.status = true, p
	}

	pool, configured, err = preparePool("brave", cfg.Brave.APIKeys)
	if err != nil {
		return nil, err
	}
	if configured {
		p := brave.New(brave.Config{
			BaseURL:       cfg.Brave.BaseURL,
			Client:        client,
			ReenableAfter: cfg.KeyReenableAfter,
			Keys:          pool,
			Breaker:       breakerFor("brave"),
		})
		searchProviders = append(searchProviders, p)
		e := entry("brave")
		e.configured, e.status = true, p
	}

	pool, configured, err = preparePool("parallel", cfg.Parallel.APIKeys)
	if err != nil {
		return nil, err
	}
	if configured {
		p := parallel.New(parallel.Config{
			BaseURL:       cfg.Parallel.BaseURL,
			Client:        client,
			ReenableAfter: cfg.KeyReenableAfter,
			Keys:          pool,
			Breaker:       breakerFor("parallel"),
		})
		searchProviders = append(searchProviders, p)
		parallelExtract = p
		e := entry("parallel")
		e.configured, e.status = true, p
	}

	pool, configured, err = preparePool("perplexity", cfg.Perplexity.APIKeys)
	if err != nil {
		return nil, err
	}
	if configured {
		p := perplexity.New(perplexity.Config{
			BaseURL:       cfg.Perplexity.BaseURL,
			Client:        client,
			ReenableAfter: cfg.KeyReenableAfter,
			Keys:          pool,
			Breaker:       breakerFor("perplexity"),
		})
		searchProviders = append(searchProviders, p)
		perplexityExtract = p
		e := entry("perplexity")
		e.configured, e.status = true, p
	}

	pool, configured, err = preparePool("you", cfg.You.APIKeys)
	if err != nil {
		return nil, err
	}
	if configured {
		p := you.New(you.Config{
			BaseURL:       cfg.You.BaseURL,
			Client:        client,
			ReenableAfter: cfg.KeyReenableAfter,
			Keys:          pool,
			Breaker:       breakerFor("you"),
		})
		searchProviders = append(searchProviders, p)
		youExtract = p
		e := entry("you")
		e.configured, e.status = true, p
	}

	pool, configured, err = preparePool("linkup", cfg.Linkup.APIKeys)
	if err != nil {
		return nil, err
	}
	if configured {
		p := linkup.New(linkup.Config{
			BaseURL:       cfg.Linkup.BaseURL,
			Client:        client,
			ReenableAfter: cfg.KeyReenableAfter,
			Keys:          pool,
			Breaker:       breakerFor("linkup"),
		})
		searchProviders = append(searchProviders, p)
		linkupExtract = p
		e := entry("linkup")
		e.configured, e.status = true, p
	}

	pool, configured, err = preparePool("kagi", cfg.Kagi.APIKeys)
	if err != nil {
		return nil, err
	}
	if configured {
		p := kagi.New(kagi.Config{
			BaseURL:       cfg.Kagi.BaseURL,
			Client:        client,
			ReenableAfter: cfg.KeyReenableAfter,
			Keys:          pool,
			Breaker:       breakerFor("kagi"),
		})
		searchProviders = append(searchProviders, p)
		kagiExtract = p
		e := entry("kagi")
		e.configured, e.status = true, p
	}

	pool, configured, err = preparePool("serper", cfg.Serper.APIKeys)
	if err != nil {
		return nil, err
	}
	if configured {
		p := serper.New(serper.Config{
			BaseURL:       cfg.Serper.BaseURL,
			Client:        client,
			ReenableAfter: cfg.KeyReenableAfter,
			Keys:          pool,
			Breaker:       breakerFor("serper"),
		})
		searchProviders = append(searchProviders, p)
		e := entry("serper")
		e.configured, e.status = true, p
	}

	pool, configured, err = preparePool("serpapi", cfg.SerpAPI.APIKeys)
	if err != nil {
		return nil, err
	}
	if configured {
		p := serpapi.New(serpapi.Config{
			BaseURL:       cfg.SerpAPI.BaseURL,
			Client:        client,
			ReenableAfter: cfg.KeyReenableAfter,
			Keys:          pool,
			Breaker:       breakerFor("serpapi"),
		})
		searchProviders = append(searchProviders, p)
		e := entry("serpapi")
		e.configured, e.status = true, p
	}

	if strings.TrimSpace(cfg.Searxng.BaseURL) != "" {
		p := searxng.New(searxng.Config{
			BaseURL:    strings.TrimSpace(cfg.Searxng.BaseURL),
			Username:   cfg.SearxngUsername,
			Password:   cfg.SearxngPassword,
			Categories: cfg.SearxngCategories,
			Language:   cfg.SearxngLanguage,
			SafeSearch: cfg.SearxngSafeSearch,
			MaxPages:   cfg.SearxngMaxPages,
			Client:     client,
			Breaker:    breakerFor("searxng"),
		})
		searchProviders = append(searchProviders, p)
		e := entry("searxng")
		e.configured, e.status = true, p
	}

	if cfg.ArxivEnabled {
		p := arxiv.New(arxiv.Config{
			BaseURL: cfg.Arxiv.BaseURL,
			Client:  client,
			Breaker: breakerFor("arxiv"),
		})
		searchProviders = append(searchProviders, p)
		e := entry("arxiv")
		e.configured, e.status = true, p
	}

	pool, configured, err = preparePool("semantic_scholar", cfg.SemanticScholar.APIKeys)
	if err != nil {
		return nil, err
	}
	if configured {
		p := semanticscholar.New(semanticscholar.Config{
			BaseURL:       cfg.SemanticScholar.BaseURL,
			Client:        client,
			ReenableAfter: cfg.KeyReenableAfter,
			Keys:          pool,
			Breaker:       breakerFor("semantic_scholar"),
		})
		searchProviders = append(searchProviders, p)
		e := entry("semantic_scholar")
		e.configured, e.status = true, p
	}

	if cfg.PubmedEnabled {
		pool, _, err = preparePool("pubmed", cfg.Pubmed.APIKeys)
		if err != nil {
			return nil, err
		}
		p := pubmed.New(pubmed.Config{
			BaseURL:       cfg.Pubmed.BaseURL,
			Client:        client,
			ReenableAfter: cfg.KeyReenableAfter,
			Keys:          pool,
			Breaker:       breakerFor("pubmed"),
			Tool:          cfg.PubmedTool,
			Email:         cfg.PubmedEmail,
		})
		searchProviders = append(searchProviders, p)
		e := entry("pubmed")
		e.configured, e.status = true, p
	}

	pool, jinaKeyed, err := preparePool("jina", cfg.Jina.APIKeys)
	if err != nil {
		return nil, err
	}
	if jinaKeyed || cfg.JinaKeyless {
		p := jina.New(jina.Config{
			BaseURL:       cfg.Jina.BaseURL,
			Client:        client,
			ReenableAfter: cfg.KeyReenableAfter,
			Keys:          pool,
			Breaker:       breakerFor("jina"),
			Keyless:       cfg.JinaKeyless,
		})
		jinaExtract = p
		e := entry("jina")
		e.configured, e.status = true, p
		e.keysNeeded = !cfg.JinaKeyless
	}

	pool, configured, err = preparePool("nimble", cfg.Nimble.APIKeys)
	if err != nil {
		return nil, err
	}
	if configured {
		p := nimble.New(nimble.Config{
			BaseURL:       cfg.Nimble.BaseURL,
			Client:        client,
			ReenableAfter: cfg.KeyReenableAfter,
			Keys:          pool,
			Breaker:       breakerFor("nimble"),
		})
		nimbleExtract = p
		e := entry("nimble")
		e.configured, e.status = true, p
	}

	pool, configured, err = preparePool("brightdata", cfg.BrightData.APIKeys)
	if err != nil {
		return nil, err
	}
	if configured {
		if strings.TrimSpace(cfg.BrightDataZone) == "" {
			logger.Warn("brightdata key configured but TRELLIS_BRIGHTDATA_ZONE is missing; provider stays not_configured")
		} else {
			p := brightdata.New(brightdata.Config{
				BaseURL:       cfg.BrightData.BaseURL,
				Client:        client,
				ReenableAfter: cfg.KeyReenableAfter,
				Keys:          pool,
				Breaker:       breakerFor("brightdata"),
				Zone:          cfg.BrightDataZone,
			})
			brightdataExtract = p
			e := entry("brightdata")
			e.configured, e.status = true, p
		}
	}

	pool, configured, err = preparePool("apify", cfg.Apify.APIKeys)
	if err != nil {
		return nil, err
	}
	if configured {
		p := apify.New(apify.Config{
			BaseURL:       cfg.Apify.BaseURL,
			Client:        client,
			ReenableAfter: cfg.KeyReenableAfter,
			Keys:          pool,
			Breaker:       breakerFor("apify"),
		})
		apifyExtract = p
		e := entry("apify")
		e.configured, e.status = true, p
	}

	pool, configured, err = preparePool("newapi", cfg.NewAPI.APIKeys)
	if err != nil {
		return nil, err
	}
	if configured {
		p := newapi.New(newapi.Config{
			BaseURL:       cfg.NewAPI.BaseURL,
			Client:        client,
			Model:         cfg.NewAPIModel,
			ReenableAfter: cfg.KeyReenableAfter,
			Keys:          pool,
			Breaker:       breakerFor("newapi"),
		})
		newapiProvider = p
		e := entry("newapi")
		e.configured, e.status = true, p
	}

	nativeProvider := native.New(native.Config{
		AllowPrivateIPs: cfg.AllowPrivateIPs,
		AllowedDomains:  cfg.NativeAllowedDomains,
		Breaker:         breakerFor("native"),
	})
	allExtractors := []provider.ExtractProvider{
		firecrawlExtract, parallelExtract, youExtract, exaExtract, epochalExtract, tavilyExtract,
		perplexityExtract, linkupExtract, kagiExtract, jinaExtract, nimbleExtract,
		brightdataExtract, apifyExtract,
	}
	extractByName := make(map[string]provider.ExtractProvider, len(allExtractors)+1)
	for _, p := range allExtractors {
		if p != nil {
			extractByName[strings.ToLower(p.Name())] = p
		}
	}
	extractProviders := make([]provider.ExtractProvider, 0, len(extractByName)+1)
	extractProviders = append(extractProviders, nativeProvider)
	extractSeen := map[string]struct{}{"native": {}}
	for _, name := range cfg.ExtractPriority {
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
	for _, name := range []string{"firecrawl", "parallel", "you", "exa", "epochal", "tavily", "perplexity", "linkup", "kagi", "jina", "nimble", "brightdata", "apify"} {
		if p, ok := extractByName[name]; ok {
			if _, dup := extractSeen[name]; !dup {
				extractProviders = append(extractProviders, p)
				extractSeen[name] = struct{}{}
			}
		}
	}
	entry("native").status = nativeProvider

	if len(searchProviders) == 0 {
		logger.Warn("no search providers configured; set a provider API key (TRELLIS_<NAME>_API_KEY) or enable a keyless provider (TRELLIS_SEARXNG_BASE_URL, TRELLIS_ARXIV_ENABLED, TRELLIS_PUBMED_ENABLED) to enable search")
	}

	healthFn := func(context.Context) []provider.HealthStatus {
		statuses := make([]provider.HealthStatus, 0, len(entries))
		for i := range entries {
			e := &entries[i]
			status := provider.HealthStatus{
				Name:       e.name,
				Configured: e.configured,
				Search:     e.search,
				Extract:    e.extract,
			}
			if !e.configured {
				status.Status = provider.HealthNotConfigured
				statuses = append(statuses, status)
				continue
			}
			status.HealthScore = tracker.Score(e.name)
			if e.status != nil {
				status.CircuitState = e.status.CircuitState()
				if e.keysNeeded {
					status.AvailableKeys = e.status.AvailableKeys()
				}
			}
			details := tracker.Details(e.name)
			status.LastError = details.LastError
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
			if e.keysNeeded && status.AvailableKeys == 0 {
				status.Status = provider.HealthNoHealthyKeys
			}
			statuses = append(statuses, status)
		}
		return statuses
	}

	extractAgg := extract.NewAggregatorWithDefaults(extractProviders, cfg.ExtractTimeout, cfg.ExtractCacheTTL, cfg.CacheCapacity, cfg.ExtractMaxTotalChars)
	extractAgg.SetHealthTracker(tracker)
	extractAgg.SetRetryBudget(cfg.RateLimitRetryBudget)
	searchAgg := search.NewAggregator(searchProviders, search.Options{
		Timeout:       cfg.SearchTimeout,
		RetryBudget:   cfg.RateLimitRetryBudget,
		CacheTTL:      cfg.SearchCacheTTL,
		CacheCapacity: cfg.CacheCapacity,
		Health:        tracker,
		Extractor:     extractAgg,
		Weights:       cfg.ProviderWeights,
		Costs:         cfg.ProviderCosts,
		Priority:      cfg.ProviderPriority,
	})

	cursorSecret := cfg.CursorSecret
	if cursorSecret == "" {
		var buf [32]byte
		if _, err := rand.Read(buf[:]); err != nil {
			return nil, fmt.Errorf("generate cursor secret: %w", err)
		}
		cursorSecret = hex.EncodeToString(buf[:])
	}
	var synthesizer research.Synthesizer
	if newapiProvider != nil {
		synthesizer = newapiProvider
	} else if xaiProvider != nil {
		synthesizer = xaiProvider
	}
	researchAgg := research.NewAggregatorWithOptions(searchAgg, extractAgg, research.Options{
		PageSize:      cfg.ResearchPageSize,
		CursorSecret:  cursorSecret,
		CacheCapacity: cfg.CacheCapacity,
		Synthesizer:   synthesizer,
	})

	tel := telemetry.NewLogger(st, 250*time.Millisecond, logger)
	mcpServer := trellismcp.NewServer(trellismcp.Options{
		Version:    version,
		Searcher:   searchAgg,
		Extractor:  extractAgg,
		Researcher: researchAgg,
		Mapper:     extractAgg,
		Health:     healthFn,
		Telemetry:  tel,
		Costs:      cfg.ProviderCosts,
	})
	mcpHandler := sdk.NewStreamableHTTPHandler(
		func(*http.Request) *sdk.Server { return mcpServer },
		&sdk.StreamableHTTPOptions{
			Stateless:                    true,
			JSONResponse:                 true,
			PropagateRequestCancellation: true,
			MaxRequestBodyBytes:          cfg.MaxBodyBytes,
		},
	)

	authGuard := tokenauth.NewGuard(st, cfg.RequireAuth, cfg.TokenRPMLimit, cfg.TokenDailyLimit)

	handler := httpapi.New(httpapi.Options{
		Searcher:       searchAgg,
		Extractor:      extractAgg,
		Researcher:     researchAgg,
		Mapper:         extractAgg,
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
		mcpServer:    mcpServer,
		healthFn:     healthFn,
		searchNames:  providerNames(searchProviders),
		extractNames: providerNames(extractProviders),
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

// MCPServer returns the MCP server for non-HTTP transports.
func (a *App) MCPServer() *sdk.Server { return a.mcpServer }

// RunMCPStdio serves MCP over stdin/stdout until ctx is cancelled or the
// transport closes.
func (a *App) RunMCPStdio(ctx context.Context) error {
	return a.mcpServer.Run(ctx, &sdk.StdioTransport{})
}

// Health returns public provider statuses (never API keys).
func (a *App) Health(ctx context.Context) []provider.HealthStatus {
	return a.healthFn(ctx)
}

// SearchProviderNames lists configured search providers in query order.
func (a *App) SearchProviderNames() []string { return a.searchNames }

// ExtractProviderNames lists configured extract providers in fallback order.
func (a *App) ExtractProviderNames() []string { return a.extractNames }

func providerNames[T interface{ Name() string }](items []T) []string {
	names := make([]string, len(items))
	for i, item := range items {
		names[i] = item.Name()
	}
	return names
}
