package config

import (
	"encoding/base64"
	"fmt"
	"log/slog"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jveko/trellis/internal/provider"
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
	DBPath               string
	RequireAuth          bool
	AdminToken           string
	TokenRPMLimit        int
	TokenDailyLimit      int
	ExtractMaxTotalChars int
	NativeAllowedDomains []string
	ProviderCosts        map[string]float64
	ProviderWeights      map[string]float64
	ProviderPriority     []string
	ExtractPriority      []string
	Warnings             []string
	StateFlushInterval   time.Duration
	RequestLogRetention  time.Duration
	RequestLogMaxRows    int
	CursorSecret         string
	ResearchPageSize     int
	Tavily               ProviderConfig
	Firecrawl            ProviderConfig
	Exa                  ProviderConfig
	Epochal              ProviderConfig
	Parallel             ProviderConfig
	You                  ProviderConfig
	Jina                 ProviderConfig
	Arxiv                ProviderConfig
	JinaKeyless          bool
	ArxivEnabled         bool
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
		DBPath:               "trellis.db",
		RequireAuth:          false,
		TokenRPMLimit:        60,
		TokenDailyLimit:      0,
		ExtractMaxTotalChars: 100000,
		ProviderCosts:        make(map[string]float64, 16),
		ProviderWeights:      make(map[string]float64, 16),
		ProviderPriority:     provider.SearchPriority(),
		ExtractPriority:      provider.ExtractPriority(),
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
	if v := strings.TrimSpace(getenv("TRELLIS_CURSOR_SECRET")); v != "" {
		cfg.CursorSecret = v
	}
	if token, err := resolveAdminToken(getenv); err != nil {
		return Config{}, err
	} else {
		cfg.AdminToken = token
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
			if provider.IsRemoved(name) {
				cfg.Warnings = append(cfg.Warnings, fmt.Sprintf("TRELLIS_PROVIDER_PRIORITY: ignoring removed provider %q", name))
				continue
			}
			info, ok := provider.ProviderInfoByName(name)
			if !ok {
				return Config{}, fmt.Errorf("TRELLIS_PROVIDER_PRIORITY: unknown provider %q", name)
			}
			if !info.Search {
				return Config{}, fmt.Errorf("TRELLIS_PROVIDER_PRIORITY: %q is not a search provider", name)
			}
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			cfg.ProviderPriority = append(cfg.ProviderPriority, name)
		}
		if len(cfg.ProviderPriority) == 0 {
			return Config{}, fmt.Errorf("TRELLIS_PROVIDER_PRIORITY: must list at least one supported provider")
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
			if provider.IsRemoved(name) {
				cfg.Warnings = append(cfg.Warnings, fmt.Sprintf("TRELLIS_EXTRACT_PRIORITY: ignoring removed provider %q", name))
				continue
			}
			info, ok := provider.ProviderInfoByName(name)
			if !ok || (!info.Extract && name != "native") {
				return Config{}, fmt.Errorf("TRELLIS_EXTRACT_PRIORITY: unknown extract provider %q", name)
			}
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			cfg.ExtractPriority = append(cfg.ExtractPriority, name)
		}
		if len(cfg.ExtractPriority) == 0 {
			return Config{}, fmt.Errorf("TRELLIS_EXTRACT_PRIORITY: must list at least one supported provider")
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
	if cfg.TokenRPMLimit, err = parseInt(getenv, "TRELLIS_TOKEN_RPM", 60, 0); err != nil {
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

	for _, p := range []struct {
		name string
		dst  *ProviderConfig
	}{
		{"TAVILY", &cfg.Tavily},
		{"FIRECRAWL", &cfg.Firecrawl},
		{"EXA", &cfg.Exa},
		{"EPOCHAL", &cfg.Epochal},
		{"PARALLEL", &cfg.Parallel},
		{"YOU", &cfg.You},
		{"JINA", &cfg.Jina},
		{"ARXIV", &cfg.Arxiv},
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
	return cfg, nil
}

// resolveAdminToken reads TRELLIS_ADMIN_TOKEN or TRELLIS_ADMIN_TOKEN_FILE,
// validates the token shape, and never echoes the token in errors.
func resolveAdminToken(getenv func(string) string) (string, error) {
	const envName = "TRELLIS_ADMIN_TOKEN"
	const fileEnvName = "TRELLIS_ADMIN_TOKEN_FILE"
	fromEnv := strings.TrimSpace(getenv(envName))
	filePath := strings.TrimSpace(getenv(fileEnvName))
	if fromEnv != "" && filePath != "" {
		return "", fmt.Errorf("%s and %s: set only one", envName, fileEnvName)
	}
	value := fromEnv
	name := envName
	if value == "" && filePath != "" {
		data, err := os.ReadFile(filePath)
		if err != nil {
			return "", fmt.Errorf("%s: %w", fileEnvName, err)
		}
		value = strings.TrimSpace(string(data))
		if value == "" {
			return "", fmt.Errorf("%s: token file is empty", fileEnvName)
		}
		name = fileEnvName
	}
	if value == "" {
		return "", nil
	}
	if !validAdminToken(value) {
		return "", fmt.Errorf("%s: invalid admin token: must be \"tok-\" followed by base64url of 32 bytes", name)
	}
	return value, nil
}

func validAdminToken(token string) bool {
	const prefix = "tok-"
	if !strings.HasPrefix(token, prefix) {
		return false
	}
	encoded := token[len(prefix):]
	if len(encoded) != 43 {
		return false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(decoded) != 32 {
		return false
	}
	return base64.RawURLEncoding.EncodeToString(decoded) == encoded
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
