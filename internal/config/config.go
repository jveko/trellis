package config

import (
	"fmt"
	"log/slog"
	"math"
	"os"
	"strconv"
	"strings"
	"time"
)

type ProviderConfig struct {
	APIKeys []string
	BaseURL string
}

type Config struct {
	Addr                 string
	LogLevel             slog.Level
	LogFormat            string
	ShutdownTimeout      time.Duration
	AllowPrivateIPs      bool
	SearchTimeout        time.Duration
	ExtractTimeout       time.Duration
	RateLimitRetryBudget time.Duration
	SearchCacheTTL       time.Duration
	ExtractCacheTTL      time.Duration
	CacheCapacity        int
	MaxBodyBytes         int64
	KeyReenableAfter     time.Duration
	XaiModel             string
	NewAPIModel          string
	DBPath               string
	RequireAuth          bool
	TokenRPMLimit        int
	TokenDailyLimit      int
	ExtractMaxTotalChars int
	NativeAllowedDomains []string
	ProviderCosts        map[string]float64
	ProviderWeights      map[string]float64
	ProviderPriority     []string
	ExtractPriority      []string
	StateFlushInterval   time.Duration
	RequestLogRetention  time.Duration
	RequestLogMaxRows    int
	CursorSecret         string
	ResearchPageSize     int
	Tavily               ProviderConfig
	Firecrawl            ProviderConfig
	Exa                  ProviderConfig
	Epochal              ProviderConfig
	Xai                  ProviderConfig
	Brave                ProviderConfig
	Parallel             ProviderConfig
	Perplexity           ProviderConfig
	You                  ProviderConfig
	Linkup               ProviderConfig
	Kagi                 ProviderConfig
	Serper               ProviderConfig
	SerpAPI              ProviderConfig
	Jina                 ProviderConfig
	Nimble               ProviderConfig
	BrightData           ProviderConfig
	Apify                ProviderConfig
	NewAPI               ProviderConfig
	Searxng              ProviderConfig
	SemanticScholar      ProviderConfig
	Arxiv                ProviderConfig
	Pubmed               ProviderConfig
	BrightDataZone       string
	JinaKeyless          bool
	ArxivEnabled         bool
	PubmedEnabled        bool
	PubmedTool           string
	PubmedEmail          string
	SearxngUsername      string
	SearxngPassword      string
	SearxngCategories    []string
	SearxngLanguage      string
	SearxngSafeSearch    int
	SearxngMaxPages      int
}

func FromEnv() (Config, error) {
	return Load(os.Getenv)
}

func Load(getenv func(string) string) (Config, error) {
	cfg := Config{
		Addr:                 ":8080",
		LogLevel:             slog.LevelInfo,
		LogFormat:            "text",
		ShutdownTimeout:      5 * time.Second,
		AllowPrivateIPs:      false,
		CacheCapacity:        4096,
		MaxBodyBytes:         1 << 20,
		XaiModel:             "grok-4.7",
		NewAPIModel:          "gpt-6.1-sol",
		DBPath:               "trellis.db",
		RequireAuth:          false,
		TokenRPMLimit:        60,
		TokenDailyLimit:      0,
		ExtractMaxTotalChars: 100000,
		ProviderCosts:        make(map[string]float64, 24),
		ProviderWeights:      make(map[string]float64, 24),
		ProviderPriority:     []string{"epochal", "exa", "firecrawl", "parallel", "perplexity", "linkup", "kagi", "serper", "serpapi", "tavily", "brave", "you", "searxng", "arxiv", "semantic_scholar", "pubmed", "jina", "nimble", "brightdata", "apify", "newapi", "xai"},
		ExtractPriority:      []string{"firecrawl", "parallel", "you", "nimble", "brightdata", "jina", "exa", "epochal", "tavily", "apify", "linkup", "kagi", "perplexity"},
		PubmedTool:           "trellis",
		SearxngCategories:    []string{"general"},
		SearxngMaxPages:      2,
		StateFlushInterval:   10 * time.Second,
		RequestLogRetention:  720 * time.Hour,
		RequestLogMaxRows:    100000,
		ResearchPageSize:     5,
	}

	if v := strings.TrimSpace(getenv("TRELLIS_DB_PATH")); v != "" {
		cfg.DBPath = v
	}
	if v := strings.TrimSpace(getenv("TRELLIS_ADDR")); v != "" {
		cfg.Addr = v
	}
	if v := strings.TrimSpace(getenv("TRELLIS_LOG_LEVEL")); v != "" {
		if err := cfg.LogLevel.UnmarshalText([]byte(v)); err != nil {
			return Config{}, fmt.Errorf("TRELLIS_LOG_LEVEL: %w", err)
		}
	}
	if v := strings.TrimSpace(getenv("TRELLIS_LOG_FORMAT")); v != "" {
		switch format := strings.ToLower(v); format {
		case "text", "json":
			cfg.LogFormat = format
		default:
			return Config{}, fmt.Errorf("TRELLIS_LOG_FORMAT: must be text or json, got %q", v)
		}
	}
	if v := strings.TrimSpace(getenv("TRELLIS_ALLOW_PRIVATE_IPS")); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return Config{}, fmt.Errorf("TRELLIS_ALLOW_PRIVATE_IPS: %w", err)
		}
		cfg.AllowPrivateIPs = b
	}
	if v, err := parseBool(getenv, "TRELLIS_REQUIRE_AUTH", false); err != nil {
		return Config{}, err
	} else {
		cfg.RequireAuth = v
	}
	if v, err := parseBool(getenv, "TRELLIS_JINA_KEYLESS", false); err != nil {
		return Config{}, err
	} else {
		cfg.JinaKeyless = v
	}
	if v, err := parseBool(getenv, "TRELLIS_ARXIV_ENABLED", false); err != nil {
		return Config{}, err
	} else {
		cfg.ArxivEnabled = v
	}
	if v, err := parseBool(getenv, "TRELLIS_PUBMED_ENABLED", false); err != nil {
		return Config{}, err
	} else {
		cfg.PubmedEnabled = v
	}
	if v := strings.TrimSpace(getenv("TRELLIS_XAI_MODEL")); v != "" {
		cfg.XaiModel = v
	}
	if v := strings.TrimSpace(getenv("TRELLIS_NEWAPI_MODEL")); v != "" {
		cfg.NewAPIModel = v
	}
	if v := strings.TrimSpace(getenv("TRELLIS_BRIGHTDATA_ZONE")); v != "" {
		cfg.BrightDataZone = v
	}
	if v := strings.TrimSpace(getenv("TRELLIS_PUBMED_TOOL")); v != "" {
		cfg.PubmedTool = v
	}
	if v := strings.TrimSpace(getenv("TRELLIS_PUBMED_EMAIL")); v != "" {
		cfg.PubmedEmail = v
	}
	if v := strings.TrimSpace(getenv("TRELLIS_SEARXNG_USERNAME")); v != "" {
		cfg.SearxngUsername = v
	}
	if v := strings.TrimSpace(getenv("TRELLIS_SEARXNG_PASSWORD")); v != "" {
		cfg.SearxngPassword = v
	}
	if v := strings.TrimSpace(getenv("TRELLIS_SEARXNG_LANGUAGE")); v != "" {
		cfg.SearxngLanguage = v
	}
	if v := strings.TrimSpace(getenv("TRELLIS_SEARXNG_CATEGORIES")); v != "" {
		cfg.SearxngCategories = nil
		for part := range strings.SplitSeq(v, ",") {
			if part = strings.ToLower(strings.TrimSpace(part)); part != "" {
				cfg.SearxngCategories = append(cfg.SearxngCategories, part)
			}
		}
	}
	if v := strings.TrimSpace(getenv("TRELLIS_CURSOR_SECRET")); v != "" {
		cfg.CursorSecret = v
	}
	if v := strings.TrimSpace(getenv("TRELLIS_NATIVE_ALLOWED_DOMAINS")); v != "" {
		for part := range strings.SplitSeq(v, ",") {
			if part = strings.ToLower(strings.TrimSpace(part)); part != "" {
				cfg.NativeAllowedDomains = append(cfg.NativeAllowedDomains, part)
			}
		}
	}
	if v := strings.TrimSpace(getenv("TRELLIS_PROVIDER_PRIORITY")); v != "" {
		cfg.ProviderPriority = nil
		seen := make(map[string]struct{})
		for part := range strings.SplitSeq(v, ",") {
			name := strings.ToLower(strings.TrimSpace(part))
			if name == "" {
				continue
			}
			switch name {
			case "tavily", "firecrawl", "exa", "epochal", "xai", "brave", "parallel", "perplexity", "you",
				"linkup", "kagi", "serper", "serpapi", "jina", "nimble", "brightdata", "apify",
				"newapi", "searxng", "arxiv", "semantic_scholar", "pubmed":
			default:
				return Config{}, fmt.Errorf("TRELLIS_PROVIDER_PRIORITY: unknown provider %q", name)
			}
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			cfg.ProviderPriority = append(cfg.ProviderPriority, name)
		}
		if len(cfg.ProviderPriority) == 0 {
			return Config{}, fmt.Errorf("TRELLIS_PROVIDER_PRIORITY: must list at least one provider")
		}
	}

	if v := strings.TrimSpace(getenv("TRELLIS_EXTRACT_PRIORITY")); v != "" {
		cfg.ExtractPriority = nil
		seen := make(map[string]struct{})
		for part := range strings.SplitSeq(v, ",") {
			name := strings.ToLower(strings.TrimSpace(part))
			if name == "" {
				continue
			}
			switch name {
			case "native", "firecrawl", "tavily", "exa", "epochal", "you", "parallel", "nimble", "brightdata", "apify", "jina", "linkup", "kagi", "perplexity":
			default:
				return Config{}, fmt.Errorf("TRELLIS_EXTRACT_PRIORITY: unknown provider %q", name)
			}
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			cfg.ExtractPriority = append(cfg.ExtractPriority, name)
		}
		if len(cfg.ExtractPriority) == 0 {
			return Config{}, fmt.Errorf("TRELLIS_EXTRACT_PRIORITY: must list at least one provider")
		}
	}

	var err error
	if cfg.SearchTimeout, err = parseDuration(getenv, "TRELLIS_SEARCH_TIMEOUT", 10*time.Second, false); err != nil {
		return Config{}, err
	}
	if cfg.RateLimitRetryBudget, err = parseDuration(getenv, "TRELLIS_RATE_LIMIT_RETRY_BUDGET", 0, true); err != nil {
		return Config{}, err
	}
	if cfg.ExtractTimeout, err = parseDuration(getenv, "TRELLIS_EXTRACT_TIMEOUT", 25*time.Second, false); err != nil {
		return Config{}, err
	}
	if cfg.SearchCacheTTL, err = parseDuration(getenv, "TRELLIS_SEARCH_CACHE_TTL", 60*time.Second, true); err != nil {
		return Config{}, err
	}
	if cfg.ExtractCacheTTL, err = parseDuration(getenv, "TRELLIS_EXTRACT_CACHE_TTL", 5*time.Minute, true); err != nil {
		return Config{}, err
	}
	if cfg.KeyReenableAfter, err = parseDuration(getenv, "TRELLIS_KEY_REENABLE_AFTER", 24*time.Hour, false); err != nil {
		return Config{}, err
	}
	if cfg.StateFlushInterval, err = parseDuration(getenv, "TRELLIS_STATE_FLUSH_INTERVAL", 10*time.Second, false); err != nil {
		return Config{}, err
	}
	if cfg.RequestLogRetention, err = parseDuration(getenv, "TRELLIS_REQUEST_LOG_RETENTION", 720*time.Hour, false); err != nil {
		return Config{}, err
	}
	if cfg.ShutdownTimeout, err = parseDuration(getenv, "TRELLIS_SHUTDOWN_TIMEOUT", 5*time.Second, false); err != nil {
		return Config{}, err
	}
	if cfg.CacheCapacity, err = parseInt(getenv, "TRELLIS_CACHE_CAPACITY", 4096, 1); err != nil {
		return Config{}, err
	}
	if cfg.MaxBodyBytes, err = parseInt64(getenv, "TRELLIS_MAX_BODY_BYTES", 1<<20); err != nil {
		return Config{}, err
	}
	if cfg.TokenRPMLimit, err = parseInt(getenv, "TRELLIS_TOKEN_RPM", 60, 1); err != nil {
		return Config{}, err
	}
	if cfg.TokenDailyLimit, err = parseInt(getenv, "TRELLIS_TOKEN_DAILY_LIMIT", 0, 0); err != nil {
		return Config{}, err
	}
	if cfg.ExtractMaxTotalChars, err = parseInt(getenv, "TRELLIS_EXTRACT_MAX_TOTAL_CHARS", 100000, 1000); err != nil {
		return Config{}, err
	}
	if cfg.RequestLogMaxRows, err = parseInt(getenv, "TRELLIS_REQUEST_LOG_MAX_ROWS", 100000, 1); err != nil {
		return Config{}, err
	}
	if cfg.ResearchPageSize, err = parseInt(getenv, "TRELLIS_RESEARCH_PAGE_SIZE", 5, 1); err != nil {
		return Config{}, err
	}
	if cfg.ResearchPageSize > 10 {
		return Config{}, fmt.Errorf("TRELLIS_RESEARCH_PAGE_SIZE: must be between 1 and 10")
	}
	if cfg.SearxngSafeSearch, err = parseInt(getenv, "TRELLIS_SEARXNG_SAFESEARCH", 0, 0); err != nil {
		return Config{}, err
	}
	if cfg.SearxngSafeSearch > 2 {
		return Config{}, fmt.Errorf("TRELLIS_SEARXNG_SAFESEARCH: must be 0, 1, or 2")
	}
	if cfg.SearxngMaxPages, err = parseInt(getenv, "TRELLIS_SEARXNG_MAX_PAGES", 2, 1); err != nil {
		return Config{}, err
	}

	for _, p := range []struct {
		name string
		dst  *ProviderConfig
	}{
		{"TAVILY", &cfg.Tavily},
		{"FIRECRAWL", &cfg.Firecrawl},
		{"EXA", &cfg.Exa},
		{"EPOCHAL", &cfg.Epochal},
		{"XAI", &cfg.Xai},
		{"BRAVE", &cfg.Brave},
		{"PARALLEL", &cfg.Parallel},
		{"PERPLEXITY", &cfg.Perplexity},
		{"YOU", &cfg.You},
		{"LINKUP", &cfg.Linkup},
		{"KAGI", &cfg.Kagi},
		{"SERPER", &cfg.Serper},
		{"SERPAPI", &cfg.SerpAPI},
		{"JINA", &cfg.Jina},
		{"NIMBLE", &cfg.Nimble},
		{"BRIGHTDATA", &cfg.BrightData},
		{"APIFY", &cfg.Apify},
		{"NEWAPI", &cfg.NewAPI},
		{"SEARXNG", &cfg.Searxng},
		{"SEMANTIC_SCHOLAR", &cfg.SemanticScholar},
		{"ARXIV", &cfg.Arxiv},
		{"PUBMED", &cfg.Pubmed},
	} {
		p.dst.APIKeys = parseKeys(getenv, "TRELLIS_"+p.name+"_API_KEY", "TRELLIS_"+p.name+"_API_KEYS")
		p.dst.BaseURL = strings.TrimSpace(getenv("TRELLIS_" + p.name + "_BASE_URL"))
		lower := strings.ToLower(p.name)
		cost, err := parseFloat(getenv, "TRELLIS_"+p.name+"_COST", 0)
		if err != nil {
			return Config{}, err
		}
		cfg.ProviderCosts[lower] = cost
		weight, err := parseFloat(getenv, "TRELLIS_"+p.name+"_WEIGHT", 1)
		if err != nil {
			return Config{}, err
		}
		if weight <= 0 {
			return Config{}, fmt.Errorf("TRELLIS_%s_WEIGHT: must be greater than zero", p.name)
		}
		cfg.ProviderWeights[lower] = weight
	}
	if len(cfg.NewAPI.APIKeys) == 0 {
		if key := strings.TrimSpace(getenv("NEWAPI_API_KEY")); key != "" {
			cfg.NewAPI.APIKeys = []string{key}
		}
	}
	if cfg.NewAPI.BaseURL == "" {
		if u := strings.TrimSpace(getenv("NEWAPI_BASE_URL")); u != "" {
			cfg.NewAPI.BaseURL = u
		}
	}
	return cfg, nil
}

func parseDuration(getenv func(string) string, name string, def time.Duration, allowZero bool) (time.Duration, error) {
	v := strings.TrimSpace(getenv(name))
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("%s: must not be negative", name)
	}
	if !allowZero && d == 0 {
		return 0, fmt.Errorf("%s: must be greater than zero", name)
	}
	return d, nil
}

func parseBool(getenv func(string) string, name string, def bool) (bool, error) {
	v := strings.TrimSpace(getenv(name))
	if v == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s: %w", name, err)
	}
	return b, nil
}

func parseInt(getenv func(string) string, name string, def int, minValue int) (int, error) {
	v := strings.TrimSpace(getenv(name))
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	if n < minValue {
		if minValue == 0 {
			return 0, fmt.Errorf("%s: must not be negative", name)
		}
		return 0, fmt.Errorf("%s: must be at least %d", name, minValue)
	}
	return n, nil
}

func parseInt64(getenv func(string) string, name string, def int64) (int64, error) {
	v := strings.TrimSpace(getenv(name))
	if v == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	if n <= 0 {
		return 0, fmt.Errorf("%s: must be greater than zero", name)
	}
	return n, nil
}

func parseFloat(getenv func(string) string, name string, def float64) (float64, error) {
	v := strings.TrimSpace(getenv(name))
	if v == "" {
		return def, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("%s: must be a finite number", name)
	}
	if f < 0 {
		return 0, fmt.Errorf("%s: must not be negative", name)
	}
	return f, nil
}

func parseKeys(getenv func(string) string, singular, plural string) []string {
	var keys []string
	add := func(k string) {
		if k == "" {
			return
		}
		for _, existing := range keys {
			if existing == k {
				return
			}
		}
		keys = append(keys, k)
	}
	add(strings.TrimSpace(getenv(singular)))
	if v := getenv(plural); v != "" {
		for raw := range strings.SplitSeq(v, ",") {
			add(strings.TrimSpace(raw))
		}
	}
	return keys
}
