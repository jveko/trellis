package config_test

import (
	"encoding/base64"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jveko/trellis/internal/config"
	"github.com/jveko/trellis/internal/provider"
)

func fakeEnv(vals map[string]string) func(string) string {
	return func(key string) string { return vals[key] }
}

func TestLoadOverridesAllFields(t *testing.T) {
	t.Parallel()
	getenv := fakeEnv(map[string]string{
		"TRELLIS_ADDR":                    " :9090 ",
		"TRELLIS_LOG_LEVEL":               "debug",
		"TRELLIS_LOG_FORMAT":              " JSON ",
		"TRELLIS_SHUTDOWN_TIMEOUT":        "10s",
		"TRELLIS_ALLOW_PRIVATE_IPS":       "true",
		"TRELLIS_SEARCH_TIMEOUT":          "2s",
		"TRELLIS_EXTRACT_TIMEOUT":         "3s",
		"TRELLIS_SEARCH_CACHE_TTL":        "30s",
		"TRELLIS_EXTRACT_CACHE_TTL":       "1m",
		"TRELLIS_CACHE_CAPACITY":          "128",
		"TRELLIS_MAX_BODY_BYTES":          "65536",
		"TRELLIS_KEY_REENABLE_AFTER":      " 48h ",
		"TRELLIS_DB_PATH":                 " /var/lib/trellis/keys.db ",
		"TRELLIS_REQUIRE_AUTH":            "true",
		"TRELLIS_JINA_KEYLESS":            "true",
		"TRELLIS_ARXIV_ENABLED":           "true",
		"TRELLIS_TOKEN_RPM":               "123",
		"TRELLIS_TOKEN_DAILY_LIMIT":       "456",
		"TRELLIS_EXTRACT_MAX_TOTAL_CHARS": "12345",
		"TRELLIS_NATIVE_ALLOWED_DOMAINS":  " Example.COM , *.CDN.Example.com ,, ",
		"TRELLIS_PROVIDER_PRIORITY":       " EXA, tavily ,exa,,brave ",
		"TRELLIS_EXTRACT_PRIORITY":        " EXA, tavily ,exa,,native ",
		"TRELLIS_STATE_FLUSH_INTERVAL":    "5s",
		"TRELLIS_REQUEST_LOG_RETENTION":   "48h",
		"TRELLIS_REQUEST_LOG_MAX_ROWS":    "500",
		"TRELLIS_CURSOR_SECRET":           " cursor-secret ",
		"TRELLIS_ADMIN_TOKEN":             " " + validAdminToken(9) + " ",
		"TRELLIS_RESEARCH_PAGE_SIZE":      "10",
		"TRELLIS_TAVILY_COST":             "0.01",
		"TRELLIS_TAVILY_WEIGHT":           "1.5",
		"TRELLIS_FIRECRAWL_COST":          "0.02",
		"TRELLIS_FIRECRAWL_WEIGHT":        "2.5",
		"TRELLIS_EXA_COST":                "0.03",
		"TRELLIS_EXA_WEIGHT":              "3.5",
		"TRELLIS_EPOCHAL_COST":            "0.22",
		"TRELLIS_EPOCHAL_WEIGHT":          "22.5",
		"TRELLIS_PARALLEL_COST":           "0.06",
		"TRELLIS_PARALLEL_WEIGHT":         "6.5",
		"TRELLIS_YOU_COST":                "0.08",
		"TRELLIS_YOU_WEIGHT":              "8.5",
		"TRELLIS_JINA_COST":               "0.13",
		"TRELLIS_JINA_WEIGHT":             "13.5",
		"TRELLIS_ARXIV_COST":              "0.20",
		"TRELLIS_ARXIV_WEIGHT":            "20.5",
		"TRELLIS_TAVILY_API_KEY":          " tk1 ",
		"TRELLIS_TAVILY_BASE_URL":         " https://tavily.example/api ",
		"TRELLIS_FIRECRAWL_API_KEY":       " fc1 ",
		"TRELLIS_FIRECRAWL_API_KEYS":      " fc2, fc1 ",
		"TRELLIS_FIRECRAWL_BASE_URL":      " https://firecrawl.example ",
		"TRELLIS_EXA_API_KEYS":            " ex1 , ex2 ",
		"TRELLIS_EXA_BASE_URL":            " https://exa.example ",
		"TRELLIS_EPOCHAL_API_KEYS":        " ep1 , ep2 ",
		"TRELLIS_EPOCHAL_BASE_URL":        " https://epochal.example ",
		"TRELLIS_PARALLEL_API_KEY":        " pl1 ",
		"TRELLIS_PARALLEL_API_KEYS":       " pl2 , pl1 ",
		"TRELLIS_PARALLEL_BASE_URL":       " https://parallel.example/v1 ",
		"TRELLIS_YOU_API_KEY":             " y1 ",
		"TRELLIS_YOU_API_KEYS":            " y2, y1 ",
		"TRELLIS_YOU_BASE_URL":            "\thttps://you.example\n",
		"TRELLIS_JINA_API_KEYS":           " jn2 , jn1 ",
		"TRELLIS_JINA_BASE_URL":           " https://jina.example ",
		"TRELLIS_ARXIV_API_KEY":           " ax1 ",
		"TRELLIS_ARXIV_API_KEYS":          " ax2, ax1 ",
		"TRELLIS_ARXIV_BASE_URL":          " https://arxiv.example ",
		"TRELLIS_UNRELATED_ENVIRONMENT":   "ignored",
	})
	cfg, err := config.Load(getenv)
	if err != nil {
		t.Fatalf("Load() error = %v, want nil", err)
	}
	if cfg.Addr != ":9090" {
		t.Fatalf("Addr = %q, want :9090", cfg.Addr)
	}
	if cfg.LogLevel != slog.LevelDebug {
		t.Fatalf("LogLevel = %v, want debug", cfg.LogLevel)
	}
	if cfg.LogFormat != "json" {
		t.Fatalf("LogFormat = %q, want json", cfg.LogFormat)
	}
	if cfg.ShutdownTimeout != 10*time.Second {
		t.Fatalf("ShutdownTimeout = %v, want 10s", cfg.ShutdownTimeout)
	}
	if !cfg.AllowPrivateIPs {
		t.Fatal("AllowPrivateIPs = false, want true")
	}
	if cfg.SearchTimeout != 2*time.Second {
		t.Fatalf("SearchTimeout = %v, want 2s", cfg.SearchTimeout)
	}
	if cfg.ExtractTimeout != 3*time.Second {
		t.Fatalf("ExtractTimeout = %v, want 3s", cfg.ExtractTimeout)
	}
	if cfg.SearchCacheTTL != 30*time.Second {
		t.Fatalf("SearchCacheTTL = %v, want 30s", cfg.SearchCacheTTL)
	}
	if cfg.ExtractCacheTTL != time.Minute {
		t.Fatalf("ExtractCacheTTL = %v, want 1m", cfg.ExtractCacheTTL)
	}
	if cfg.CacheCapacity != 128 {
		t.Fatalf("CacheCapacity = %d, want 128", cfg.CacheCapacity)
	}
	if cfg.MaxBodyBytes != 65536 {
		t.Fatalf("MaxBodyBytes = %d, want 65536", cfg.MaxBodyBytes)
	}
	if cfg.KeyReenableAfter != 48*time.Hour {
		t.Fatalf("KeyReenableAfter = %v, want 48h", cfg.KeyReenableAfter)
	}
	if cfg.DBPath != "/var/lib/trellis/keys.db" {
		t.Fatalf("DBPath = %q, want trimmed /var/lib/trellis/keys.db", cfg.DBPath)
	}
	if !cfg.RequireAuth {
		t.Fatal("RequireAuth = false, want true")
	}
	if !cfg.JinaKeyless || !cfg.ArxivEnabled {
		t.Fatalf("provider toggles = jina:%v arxiv:%v, want both true", cfg.JinaKeyless, cfg.ArxivEnabled)
	}
	if cfg.TokenRPMLimit != 123 {
		t.Fatalf("TokenRPMLimit = %d, want 123", cfg.TokenRPMLimit)
	}
	if cfg.TokenDailyLimit != 456 {
		t.Fatalf("TokenDailyLimit = %d, want 456", cfg.TokenDailyLimit)
	}
	if cfg.ExtractMaxTotalChars != 12345 {
		t.Fatalf("ExtractMaxTotalChars = %d, want 12345", cfg.ExtractMaxTotalChars)
	}
	if want := []string{"example.com", "*.cdn.example.com"}; !reflect.DeepEqual(cfg.NativeAllowedDomains, want) {
		t.Fatalf("NativeAllowedDomains = %#v, want %#v", cfg.NativeAllowedDomains, want)
	}
	if want := []string{"exa", "tavily"}; !reflect.DeepEqual(cfg.ProviderPriority, want) {
		t.Fatalf("ProviderPriority = %#v, want %#v", cfg.ProviderPriority, want)
	}
	if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], `ignoring removed provider "brave"`) {
		t.Fatalf("Warnings = %#v, want one warning for removed provider brave", cfg.Warnings)
	}
	if want := []string{"exa", "tavily", "native"}; !reflect.DeepEqual(cfg.ExtractPriority, want) {
		t.Fatalf("ExtractPriority = %#v, want %#v", cfg.ExtractPriority, want)
	}
	if cfg.StateFlushInterval != 5*time.Second {
		t.Fatalf("StateFlushInterval = %v, want 5s", cfg.StateFlushInterval)
	}
	if cfg.RequestLogRetention != 48*time.Hour {
		t.Fatalf("RequestLogRetention = %v, want 48h", cfg.RequestLogRetention)
	}
	if cfg.RequestLogMaxRows != 500 {
		t.Fatalf("RequestLogMaxRows = %d, want 500", cfg.RequestLogMaxRows)
	}
	if cfg.CursorSecret != "cursor-secret" {
		t.Fatalf("CursorSecret = %q, want cursor-secret", cfg.CursorSecret)
	}
	if cfg.AdminToken != validAdminToken(9) {
		t.Fatalf("AdminToken = %q, want valid env admin token", cfg.AdminToken)
	}
	if cfg.ResearchPageSize != 10 {
		t.Fatalf("ResearchPageSize = %d, want 10", cfg.ResearchPageSize)
	}
	wantCosts := map[string]float64{
		"tavily":    0.01,
		"firecrawl": 0.02,
		"exa":       0.03,
		"epochal":   0.22,
		"parallel":  0.06,
		"you":       0.08,
		"jina":      0.13,
		"arxiv":     0.20,
	}
	if !reflect.DeepEqual(cfg.ProviderCosts, wantCosts) {
		t.Fatalf("ProviderCosts = %#v, want %#v", cfg.ProviderCosts, wantCosts)
	}
	wantWeights := map[string]float64{
		"tavily":    1.5,
		"firecrawl": 2.5,
		"exa":       3.5,
		"epochal":   22.5,
		"parallel":  6.5,
		"you":       8.5,
		"jina":      13.5,
		"arxiv":     20.5,
	}
	if !reflect.DeepEqual(cfg.ProviderWeights, wantWeights) {
		t.Fatalf("ProviderWeights = %#v, want %#v", cfg.ProviderWeights, wantWeights)
	}
	wantProviders := map[string]struct {
		keys []string
		url  string
	}{
		"tavily":    {keys: []string{"tk1"}, url: "https://tavily.example/api"},
		"firecrawl": {keys: []string{"fc1", "fc2"}, url: "https://firecrawl.example"},
		"exa":       {keys: []string{"ex1", "ex2"}, url: "https://exa.example"},
		"epochal":   {keys: []string{"ep1", "ep2"}, url: "https://epochal.example"},
		"parallel":  {keys: []string{"pl1", "pl2"}, url: "https://parallel.example/v1"},
		"you":       {keys: []string{"y1", "y2"}, url: "https://you.example"},
		"jina":      {keys: []string{"jn2", "jn1"}, url: "https://jina.example"},
		"arxiv":     {keys: []string{"ax1", "ax2"}, url: "https://arxiv.example"},
	}
	for _, pv := range providerViews {
		want, ok := wantProviders[pv.name]
		if !ok {
			t.Fatalf("providerViews contains %q with no expected config", pv.name)
		}
		pc := pv.get(cfg)
		if !reflect.DeepEqual(pc.APIKeys, want.keys) || pc.BaseURL != want.url {
			t.Fatalf("%s config = keys %#v url %q, want keys %#v url %q",
				pv.name, pc.APIKeys, pc.BaseURL, want.keys, want.url)
		}
	}
}

func TestNativeAllowedDomainsParsing(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		raw  string
		want []string
	}{
		{name: "blank yields nil", raw: "   ", want: nil},
		{name: "commas only yield nil", raw: " , , ", want: nil},
		{name: "trims, lowercases, and drops empty segments", raw: " Example.COM , *.CDN.Example.com ,, ", want: []string{"example.com", "*.cdn.example.com"}},
		{name: "single entry", raw: "docs.example.org", want: []string{"docs.example.org"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := config.Load(fakeEnv(map[string]string{"TRELLIS_NATIVE_ALLOWED_DOMAINS": tc.raw}))
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			if !reflect.DeepEqual(cfg.NativeAllowedDomains, tc.want) {
				t.Fatalf("NativeAllowedDomains = %#v, want %#v", cfg.NativeAllowedDomains, tc.want)
			}
		})
	}
}

func TestProviderPriorityParsing(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		raw      string
		want     []string
		warnings int
	}{
		{name: "trims lowercases dedupes skips blanks", raw: " EXA, tavily ,exa,, ", want: []string{"exa", "tavily"}},
		{name: "single provider", raw: " Exa ", want: []string{"exa"}},
		{name: "explicit env replaces default order", raw: "tavily,exa", want: []string{"tavily", "exa"}},
		{name: "kept search providers accepted", raw: " Parallel , YOU , exa,arxiv ", want: []string{"parallel", "you", "exa", "arxiv"}},
		{name: "removed provider skipped with warning", raw: "exa,brave,tavily", want: []string{"exa", "tavily"}, warnings: 1},
		{name: "blank env yields registry default", raw: "   ", want: provider.SearchPriority()},
		{name: "empty env yields registry default", raw: "", want: provider.SearchPriority()},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := config.Load(fakeEnv(map[string]string{"TRELLIS_PROVIDER_PRIORITY": tc.raw}))
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			if !reflect.DeepEqual(cfg.ProviderPriority, tc.want) {
				t.Fatalf("ProviderPriority = %#v, want %#v", cfg.ProviderPriority, tc.want)
			}
			if len(cfg.Warnings) != tc.warnings {
				t.Fatalf("Warnings = %#v, want %d warning(s)", cfg.Warnings, tc.warnings)
			}
		})
	}
}

func TestProviderPriorityValidation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		raw      string
		wantPart string
	}{
		{name: "unknown provider", raw: "tavily,nope", wantPart: "unknown provider"},
		{name: "unknown provider mixed case", raw: "tavily,NOTREAL", wantPart: "notreal"},
		{name: "legacy keyword is unknown provider", raw: "legacy", wantPart: `unknown provider "legacy"`},
		{name: "extract-only provider rejected", raw: "jina", wantPart: `"jina" is not a search provider`},
		{name: "only removed providers", raw: "brave,perplexity", wantPart: "at least one supported provider"},
		{name: "commas only", raw: ",,,", wantPart: "at least one supported provider"},
		{name: "blank items only", raw: " , , ", wantPart: "at least one supported provider"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := config.Load(fakeEnv(map[string]string{"TRELLIS_PROVIDER_PRIORITY": tc.raw}))
			if err == nil {
				t.Fatalf("Load() error = nil for TRELLIS_PROVIDER_PRIORITY=%q, want error", tc.raw)
			}
			if !strings.Contains(err.Error(), "TRELLIS_PROVIDER_PRIORITY") {
				t.Fatalf("error = %q, want to name TRELLIS_PROVIDER_PRIORITY", err)
			}
			if !strings.Contains(err.Error(), tc.wantPart) {
				t.Fatalf("error = %q, want substring %q", err, tc.wantPart)
			}
		})
	}
}

func TestExtractPriorityParsing(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		raw      string
		want     []string
		warnings int
	}{
		{name: "trims lowercases dedupes and allows native", raw: " Native, Firecrawl ,native,, EXA ", want: []string{"native", "firecrawl", "exa"}},
		{name: "single extract provider", raw: " Tavily ", want: []string{"tavily"}},
		{name: "explicit env replaces default order", raw: "tavily,exa,native", want: []string{"tavily", "exa", "native"}},
		{name: "all kept extract providers accepted", raw: "native,firecrawl,parallel,you,exa,epochal,tavily,jina", want: []string{"native", "firecrawl", "parallel", "you", "exa", "epochal", "tavily", "jina"}},
		{name: "removed provider skipped with warning", raw: "firecrawl,perplexity,nimble,native", want: []string{"firecrawl", "native"}, warnings: 2},
		{name: "blank env yields registry default", raw: "   ", want: provider.ExtractPriority()},
		{name: "empty env yields registry default", raw: "", want: provider.ExtractPriority()},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := config.Load(fakeEnv(map[string]string{"TRELLIS_EXTRACT_PRIORITY": tc.raw}))
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			if !reflect.DeepEqual(cfg.ExtractPriority, tc.want) {
				t.Fatalf("ExtractPriority = %#v, want %#v", cfg.ExtractPriority, tc.want)
			}
			if len(cfg.Warnings) != tc.warnings {
				t.Fatalf("Warnings = %#v, want %d warning(s)", cfg.Warnings, tc.warnings)
			}
		})
	}
}

func TestExtractPriorityValidation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		raw      string
		wantPart string
	}{
		{name: "unknown provider", raw: "firecrawl,nope", wantPart: `unknown extract provider "nope"`},
		{name: "unknown provider mixed case", raw: "tavily,NOTREAL", wantPart: "notreal"},
		{name: "search-only provider rejected", raw: "arxiv", wantPart: `unknown extract provider "arxiv"`},
		{name: "only removed providers", raw: "brave,perplexity", wantPart: "at least one supported provider"},
		{name: "commas only", raw: ",,,", wantPart: "at least one supported provider"},
		{name: "blank items only", raw: " , , ", wantPart: "at least one supported provider"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := config.Load(fakeEnv(map[string]string{"TRELLIS_EXTRACT_PRIORITY": tc.raw}))
			if err == nil {
				t.Fatalf("Load() error = nil for TRELLIS_EXTRACT_PRIORITY=%q, want error", tc.raw)
			}
			if !strings.Contains(err.Error(), "TRELLIS_EXTRACT_PRIORITY") {
				t.Fatalf("error = %q, want to name TRELLIS_EXTRACT_PRIORITY", err)
			}
			if !strings.Contains(err.Error(), tc.wantPart) {
				t.Fatalf("error = %q, want substring %q", err, tc.wantPart)
			}
		})
	}
}

type providerView struct {
	name      string
	singular  string
	plural    string
	costEnv   string
	weightEnv string
	get       func(config.Config) config.ProviderConfig
}

var providerViews = []providerView{
	{name: "tavily", singular: "TRELLIS_TAVILY_API_KEY", plural: "TRELLIS_TAVILY_API_KEYS", costEnv: "TRELLIS_TAVILY_COST", weightEnv: "TRELLIS_TAVILY_WEIGHT", get: func(c config.Config) config.ProviderConfig { return c.Tavily }},
	{name: "firecrawl", singular: "TRELLIS_FIRECRAWL_API_KEY", plural: "TRELLIS_FIRECRAWL_API_KEYS", costEnv: "TRELLIS_FIRECRAWL_COST", weightEnv: "TRELLIS_FIRECRAWL_WEIGHT", get: func(c config.Config) config.ProviderConfig { return c.Firecrawl }},
	{name: "exa", singular: "TRELLIS_EXA_API_KEY", plural: "TRELLIS_EXA_API_KEYS", costEnv: "TRELLIS_EXA_COST", weightEnv: "TRELLIS_EXA_WEIGHT", get: func(c config.Config) config.ProviderConfig { return c.Exa }},
	{name: "epochal", singular: "TRELLIS_EPOCHAL_API_KEY", plural: "TRELLIS_EPOCHAL_API_KEYS", costEnv: "TRELLIS_EPOCHAL_COST", weightEnv: "TRELLIS_EPOCHAL_WEIGHT", get: func(c config.Config) config.ProviderConfig { return c.Epochal }},
	{name: "parallel", singular: "TRELLIS_PARALLEL_API_KEY", plural: "TRELLIS_PARALLEL_API_KEYS", costEnv: "TRELLIS_PARALLEL_COST", weightEnv: "TRELLIS_PARALLEL_WEIGHT", get: func(c config.Config) config.ProviderConfig { return c.Parallel }},
	{name: "you", singular: "TRELLIS_YOU_API_KEY", plural: "TRELLIS_YOU_API_KEYS", costEnv: "TRELLIS_YOU_COST", weightEnv: "TRELLIS_YOU_WEIGHT", get: func(c config.Config) config.ProviderConfig { return c.You }},
	{name: "jina", singular: "TRELLIS_JINA_API_KEY", plural: "TRELLIS_JINA_API_KEYS", costEnv: "TRELLIS_JINA_COST", weightEnv: "TRELLIS_JINA_WEIGHT", get: func(c config.Config) config.ProviderConfig { return c.Jina }},
	{name: "arxiv", singular: "TRELLIS_ARXIV_API_KEY", plural: "TRELLIS_ARXIV_API_KEYS", costEnv: "TRELLIS_ARXIV_COST", weightEnv: "TRELLIS_ARXIV_WEIGHT", get: func(c config.Config) config.ProviderConfig { return c.Arxiv }},
}

func TestProviderKeyParsing(t *testing.T) {
	t.Parallel()
	for _, pv := range providerViews {
		t.Run(pv.name, func(t *testing.T) {
			t.Parallel()
			tests := []struct {
				name string
				vals map[string]string
				want []string
			}{
				{
					name: "singular only loads one key",
					vals: map[string]string{pv.singular: " k1 "},
					want: []string{"k1"},
				},
				{
					name: "singular is not split on comma",
					vals: map[string]string{pv.singular: "a,b"},
					want: []string{"a,b"},
				},
				{
					name: "plural only trims and splits",
					vals: map[string]string{pv.plural: " k2, k3 "},
					want: []string{"k2", "k3"},
				},
				{
					name: "singular then plural merged deduped",
					vals: map[string]string{
						pv.singular: " k1 ",
						pv.plural:   " k2, k1 ,, k3, k2 , ",
					},
					want: []string{"k1", "k2", "k3"},
				},
				{
					name: "blank values produce nil",
					vals: map[string]string{
						pv.singular: "   ",
						pv.plural:   " , , ",
					},
					want: nil,
				},
				{
					name: "absent values produce nil",
					vals: map[string]string{},
					want: nil,
				},
			}
			for _, tc := range tests {
				t.Run(tc.name, func(t *testing.T) {
					t.Parallel()
					cfg, err := config.Load(fakeEnv(tc.vals))
					if err != nil {
						t.Fatalf("Load() error = %v", err)
					}
					if got := pv.get(cfg).APIKeys; !reflect.DeepEqual(got, tc.want) {
						t.Fatalf("%s APIKeys = %#v, want %#v", pv.name, got, tc.want)
					}
				})
			}
		})
	}
}

func TestProviderKeysWiredPerProvider(t *testing.T) {
	t.Parallel()
	cfg, err := config.Load(fakeEnv(map[string]string{
		"TRELLIS_TAVILY_API_KEY":    "t1",
		"TRELLIS_FIRECRAWL_API_KEY": "f1",
		"TRELLIS_EXA_API_KEY":       "e1",
		"TRELLIS_EPOCHAL_API_KEY":   "ep1",
		"TRELLIS_PARALLEL_API_KEY":  "pa1",
		"TRELLIS_YOU_API_KEY":       "yo1",
		"TRELLIS_JINA_API_KEY":      "j1",
		"TRELLIS_ARXIV_API_KEY":     "a1",
	}))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if !reflect.DeepEqual(cfg.Tavily.APIKeys, []string{"t1"}) ||
		!reflect.DeepEqual(cfg.Firecrawl.APIKeys, []string{"f1"}) ||
		!reflect.DeepEqual(cfg.Exa.APIKeys, []string{"e1"}) ||
		!reflect.DeepEqual(cfg.Epochal.APIKeys, []string{"ep1"}) ||
		!reflect.DeepEqual(cfg.Parallel.APIKeys, []string{"pa1"}) ||
		!reflect.DeepEqual(cfg.You.APIKeys, []string{"yo1"}) ||
		!reflect.DeepEqual(cfg.Jina.APIKeys, []string{"j1"}) ||
		!reflect.DeepEqual(cfg.Arxiv.APIKeys, []string{"a1"}) {
		t.Fatalf("provider keys = tavily %v firecrawl %v exa %v epochal %v parallel %v you %v jina %v arxiv %v",
			cfg.Tavily.APIKeys, cfg.Firecrawl.APIKeys, cfg.Exa.APIKeys, cfg.Epochal.APIKeys,
			cfg.Parallel.APIKeys, cfg.You.APIKeys, cfg.Jina.APIKeys, cfg.Arxiv.APIKeys)
	}
}

func TestRemovedProviderEnvIgnored(t *testing.T) {
	t.Parallel()
	cfg, err := config.Load(fakeEnv(map[string]string{
		"TRELLIS_XAI_API_KEY":       "x1",
		"TRELLIS_BRAVE_BASE_URL":    "https://brave.example",
		"TRELLIS_XAI_COST":          "not-a-number",
		"TRELLIS_SEARXNG_MAX_PAGES": "bogus",
		"TRELLIS_PUBMED_ENABLED":    "maybe",
		"TRELLIS_NEWAPI_API_KEY":    "nw1",
		"TRELLIS_NEWAPI_BASE_URL":   "https://newapi.example/v1",
		"NEWAPI_API_KEY":            "legacy-key",
		"NEWAPI_BASE_URL":           "https://legacy.example/v1",
	}))
	if err != nil {
		t.Fatalf("Load() error = %v, want removed provider env ignored", err)
	}
	if len(cfg.Warnings) != 0 {
		t.Fatalf("Warnings = %#v, want none for ignored env vars", cfg.Warnings)
	}
	if len(cfg.ProviderCosts) != len(providerViews) || len(cfg.ProviderWeights) != len(providerViews) {
		t.Fatalf("len costs/weights = %d/%d, want %d each",
			len(cfg.ProviderCosts), len(cfg.ProviderWeights), len(providerViews))
	}
	for _, removed := range []string{"xai", "brave", "perplexity", "newapi", "searxng", "pubmed"} {
		if _, ok := cfg.ProviderCosts[removed]; ok {
			t.Fatalf("ProviderCosts contains removed provider %q", removed)
		}
		if _, ok := cfg.ProviderWeights[removed]; ok {
			t.Fatalf("ProviderWeights contains removed provider %q", removed)
		}
	}
}

func TestInvalidEnvValuesNameEnvVar(t *testing.T) {
	t.Parallel()
	tests := []struct {
		env   string
		value string
	}{
		{"TRELLIS_LOG_LEVEL", "loud"},
		{"TRELLIS_LOG_FORMAT", "xml"},
		{"TRELLIS_SHUTDOWN_TIMEOUT", "nope"},
		{"TRELLIS_SHUTDOWN_TIMEOUT", "0s"},
		{"TRELLIS_SHUTDOWN_TIMEOUT", "-1s"},
		{"TRELLIS_ALLOW_PRIVATE_IPS", "maybe"},
		{"TRELLIS_REQUIRE_AUTH", "maybe"},
		{"TRELLIS_JINA_KEYLESS", "maybe"},
		{"TRELLIS_ARXIV_ENABLED", "maybe"},
		{"TRELLIS_SEARCH_TIMEOUT", "not-a-duration"},
		{"TRELLIS_EXTRACT_TIMEOUT", "nope"},
		{"TRELLIS_SEARCH_CACHE_TTL", "nope"},
		{"TRELLIS_EXTRACT_CACHE_TTL", "nope"},
		{"TRELLIS_KEY_REENABLE_AFTER", "nope"},
		{"TRELLIS_STATE_FLUSH_INTERVAL", "nope"},
		{"TRELLIS_REQUEST_LOG_RETENTION", "nope"},
		{"TRELLIS_CACHE_CAPACITY", "abc"},
		{"TRELLIS_MAX_BODY_BYTES", "abc"},
		{"TRELLIS_TOKEN_RPM", "abc"},
		{"TRELLIS_TOKEN_DAILY_LIMIT", "abc"},
		{"TRELLIS_EXTRACT_MAX_TOTAL_CHARS", "abc"},
		{"TRELLIS_REQUEST_LOG_MAX_ROWS", "abc"},
		{"TRELLIS_RESEARCH_PAGE_SIZE", "abc"},
		{"TRELLIS_SEARCH_TIMEOUT", "0s"},
		{"TRELLIS_EXTRACT_TIMEOUT", "0s"},
		{"TRELLIS_KEY_REENABLE_AFTER", "0s"},
		{"TRELLIS_STATE_FLUSH_INTERVAL", "0s"},
		{"TRELLIS_REQUEST_LOG_RETENTION", "0s"},
		{"TRELLIS_SEARCH_TIMEOUT", "-1s"},
		{"TRELLIS_EXTRACT_TIMEOUT", "-1s"},
		{"TRELLIS_KEY_REENABLE_AFTER", "-1s"},
		{"TRELLIS_STATE_FLUSH_INTERVAL", "-1s"},
		{"TRELLIS_REQUEST_LOG_RETENTION", "-1s"},
		{"TRELLIS_SEARCH_CACHE_TTL", "-1s"},
		{"TRELLIS_EXTRACT_CACHE_TTL", "-1s"},
		{"TRELLIS_CACHE_CAPACITY", "0"},
		{"TRELLIS_CACHE_CAPACITY", "-5"},
		{"TRELLIS_MAX_BODY_BYTES", "0"},
		{"TRELLIS_MAX_BODY_BYTES", "-1"},
		{"TRELLIS_TOKEN_RPM", "-1"},
		{"TRELLIS_TOKEN_DAILY_LIMIT", "-1"},
		{"TRELLIS_EXTRACT_MAX_TOTAL_CHARS", "999"},
		{"TRELLIS_EXTRACT_MAX_TOTAL_CHARS", "-1"},
		{"TRELLIS_REQUEST_LOG_MAX_ROWS", "0"},
		{"TRELLIS_REQUEST_LOG_MAX_ROWS", "-1"},
		{"TRELLIS_RESEARCH_PAGE_SIZE", "0"},
		{"TRELLIS_RESEARCH_PAGE_SIZE", "-1"},
		{"TRELLIS_RESEARCH_PAGE_SIZE", "11"},
	}
	for _, tc := range tests {
		t.Run(tc.env+"="+tc.value, func(t *testing.T) {
			t.Parallel()
			_, err := config.Load(fakeEnv(map[string]string{tc.env: tc.value}))
			if err == nil {
				t.Fatalf("Load() error = nil for %s=%q, want error", tc.env, tc.value)
			}
			if !strings.Contains(err.Error(), tc.env) {
				t.Fatalf("error = %q, want to name %s", err, tc.env)
			}
		})
	}
}

func TestTokenRPMZeroDisablesDefaultLimit(t *testing.T) {
	t.Parallel()
	cfg, err := config.Load(fakeEnv(map[string]string{"TRELLIS_TOKEN_RPM": "0"}))
	if err != nil {
		t.Fatalf("Load() error = %v, want nil for TRELLIS_TOKEN_RPM=0", err)
	}
	if cfg.TokenRPMLimit != 0 {
		t.Fatalf("TokenRPMLimit = %d, want 0", cfg.TokenRPMLimit)
	}
}

func TestInvalidProviderCostAndWeightValues(t *testing.T) {
	t.Parallel()
	for _, pv := range providerViews {
		tests := []struct {
			env   string
			value string
		}{
			{pv.costEnv, "abc"},
			{pv.costEnv, "-0.01"},
			{pv.weightEnv, "abc"},
			{pv.weightEnv, "0"},
			{pv.weightEnv, "-2"},
		}
		for _, tc := range tests {
			t.Run(pv.name+"/"+tc.env+"="+tc.value, func(t *testing.T) {
				t.Parallel()
				_, err := config.Load(fakeEnv(map[string]string{tc.env: tc.value}))
				if err == nil {
					t.Fatalf("Load() error = nil for %s=%q, want error", tc.env, tc.value)
				}
				if !strings.Contains(err.Error(), tc.env) {
					t.Fatalf("error = %q, want to name %s", err, tc.env)
				}
			})
		}
	}
}

func TestProviderNonFiniteValuesRejected(t *testing.T) {
	t.Parallel()
	tests := []struct {
		env   string
		value string
	}{
		{"TRELLIS_TAVILY_WEIGHT", "NaN"},
		{"TRELLIS_EXA_COST", "Inf"},
		{"TRELLIS_EXA_COST", "-Inf"},
		{"TRELLIS_TAVILY_WEIGHT", "Inf"},
		{"TRELLIS_TAVILY_COST", "NaN"},
	}
	for _, tc := range tests {
		t.Run(tc.env+"="+tc.value, func(t *testing.T) {
			t.Parallel()
			_, err := config.Load(fakeEnv(map[string]string{tc.env: tc.value}))
			if err == nil {
				t.Fatalf("Load() error = nil for %s=%q, want error", tc.env, tc.value)
			}
			if !strings.Contains(err.Error(), tc.env) {
				t.Fatalf("error = %q, want to name %s", err, tc.env)
			}
			if !strings.Contains(err.Error(), "finite") {
				t.Fatalf("error = %q, want finite-number validation message", err)
			}
		})
	}
}

func TestLoadBoundaryValues(t *testing.T) {
	t.Parallel()
	cfg, err := config.Load(fakeEnv(map[string]string{
		"TRELLIS_TOKEN_RPM":               "1",
		"TRELLIS_TOKEN_DAILY_LIMIT":       "0",
		"TRELLIS_EXTRACT_MAX_TOTAL_CHARS": "1000",
		"TRELLIS_REQUEST_LOG_MAX_ROWS":    "1",
		"TRELLIS_RESEARCH_PAGE_SIZE":      "1",
		"TRELLIS_TAVILY_COST":             "0",
		"TRELLIS_TAVILY_WEIGHT":           "0.0001",
		"TRELLIS_EXA_COST":                "0",
		"TRELLIS_EXA_WEIGHT":              "1e-6",
		"TRELLIS_FIRECRAWL_WEIGHT":        "999",
	}))
	if err != nil {
		t.Fatalf("Load() boundary values error = %v", err)
	}
	if cfg.TokenRPMLimit != 1 || cfg.TokenDailyLimit != 0 || cfg.ExtractMaxTotalChars != 1000 ||
		cfg.RequestLogMaxRows != 1 || cfg.ResearchPageSize != 1 {
		t.Fatalf("boundary limits = rpm %d daily %d extract %d rows %d page %d",
			cfg.TokenRPMLimit, cfg.TokenDailyLimit, cfg.ExtractMaxTotalChars, cfg.RequestLogMaxRows, cfg.ResearchPageSize)
	}
	if cfg.ProviderCosts["tavily"] != 0 || cfg.ProviderCosts["exa"] != 0 ||
		cfg.ProviderWeights["tavily"] != 0.0001 || cfg.ProviderWeights["exa"] != 1e-6 ||
		cfg.ProviderWeights["firecrawl"] != 999 {
		t.Fatalf("boundary provider settings costs=%v weights=%v", cfg.ProviderCosts, cfg.ProviderWeights)
	}

	cfg, err = config.Load(fakeEnv(map[string]string{
		"TRELLIS_RESEARCH_PAGE_SIZE": "10",
	}))
	if err != nil {
		t.Fatalf("Load(page size 10) error = %v", err)
	}
	if cfg.ResearchPageSize != 10 {
		t.Fatalf("ResearchPageSize = %d, want 10", cfg.ResearchPageSize)
	}
}

func TestCacheTTLZeroAllowed(t *testing.T) {
	t.Parallel()
	cfg, err := config.Load(fakeEnv(map[string]string{
		"TRELLIS_SEARCH_CACHE_TTL":  "0s",
		"TRELLIS_EXTRACT_CACHE_TTL": "0s",
	}))
	if err != nil {
		t.Fatalf("Load() error = %v, want nil for zero cache TTL", err)
	}
	if cfg.SearchCacheTTL != 0 || cfg.ExtractCacheTTL != 0 {
		t.Fatalf("cache TTLs = search %v extract %v, want both 0", cfg.SearchCacheTTL, cfg.ExtractCacheTTL)
	}
}

func TestLoadRateLimitRetryBudget(t *testing.T) {
	cfg, err := config.Load(func(key string) string {
		if key == "TRELLIS_RATE_LIMIT_RETRY_BUDGET" {
			return "15s"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.RateLimitRetryBudget != 15*time.Second {
		t.Fatalf("RateLimitRetryBudget = %v, want 15s", cfg.RateLimitRetryBudget)
	}
	if _, err := config.Load(func(key string) string {
		if key == "TRELLIS_RATE_LIMIT_RETRY_BUDGET" {
			return "-1s"
		}
		return ""
	}); err == nil {
		t.Fatal("Load() negative rate-limit retry budget error = nil, want error")
	}
}

func validAdminToken(seed byte) string {
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = seed + byte(i)
	}
	return "tok-" + base64.RawURLEncoding.EncodeToString(raw)
}

func TestAdminTokenFromEnv(t *testing.T) {
	t.Parallel()
	token := validAdminToken(1)
	cfg, err := config.Load(fakeEnv(map[string]string{
		"TRELLIS_ADMIN_TOKEN": "  " + token + "\n",
	}))
	if err != nil {
		t.Fatalf("Load() error = %v, want nil", err)
	}
	if cfg.AdminToken != token {
		t.Fatalf("AdminToken = %q, want trimmed valid token", cfg.AdminToken)
	}
}

func TestAdminTokenFromFileTrimsWhitespace(t *testing.T) {
	t.Parallel()
	token := validAdminToken(2)
	path := filepath.Join(t.TempDir(), "admin-token")
	if err := os.WriteFile(path, []byte("  "+token+"\n"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	cfg, err := config.Load(fakeEnv(map[string]string{
		"TRELLIS_ADMIN_TOKEN_FILE": path,
	}))
	if err != nil {
		t.Fatalf("Load() error = %v, want nil", err)
	}
	if cfg.AdminToken != token {
		t.Fatalf("AdminToken = %q, want token from file with whitespace trimmed", cfg.AdminToken)
	}
}

func TestAdminTokenValidationRejectsInvalidValues(t *testing.T) {
	t.Parallel()
	valid := validAdminToken(3)
	tests := []struct {
		name  string
		token string
	}{
		{name: "bad prefix", token: "bad-" + strings.TrimPrefix(valid, "tok-")},
		{name: "missing prefix", token: strings.TrimPrefix(valid, "tok-")},
		{name: "bad base64", token: "tok-" + strings.Repeat("!", 43)},
		{name: "too short", token: "tok-" + base64.RawURLEncoding.EncodeToString(make([]byte, 31))},
		{name: "too long", token: "tok-" + base64.RawURLEncoding.EncodeToString(make([]byte, 33))},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := config.Load(fakeEnv(map[string]string{"TRELLIS_ADMIN_TOKEN": tc.token}))
			if err == nil {
				t.Fatalf("Load() error = nil for %s, want error", tc.name)
			}
			if !strings.Contains(err.Error(), "TRELLIS_ADMIN_TOKEN") {
				t.Fatalf("error = %q, want to name TRELLIS_ADMIN_TOKEN", err)
			}
			if strings.Contains(err.Error(), tc.token) {
				t.Fatalf("error = %q, leaked token value", err)
			}
		})
	}
}

func TestAdminTokenBothEnvVarsRejected(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "admin-token")
	if err := os.WriteFile(path, []byte(validAdminToken(4)), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	token := validAdminToken(5)
	_, err := config.Load(fakeEnv(map[string]string{
		"TRELLIS_ADMIN_TOKEN":      token,
		"TRELLIS_ADMIN_TOKEN_FILE": path,
	}))
	if err == nil {
		t.Fatal("Load() error = nil, want error when both env vars are set")
	}
	if !strings.Contains(err.Error(), "TRELLIS_ADMIN_TOKEN") || !strings.Contains(err.Error(), "TRELLIS_ADMIN_TOKEN_FILE") {
		t.Fatalf("error = %q, want both env var names", err)
	}
	if strings.Contains(err.Error(), token) {
		t.Fatalf("error = %q, leaked token value", err)
	}
}

func TestAdminTokenFileErrors(t *testing.T) {
	t.Parallel()
	t.Run("missing file", func(t *testing.T) {
		t.Parallel()
		_, err := config.Load(fakeEnv(map[string]string{
			"TRELLIS_ADMIN_TOKEN_FILE": filepath.Join(t.TempDir(), "does-not-exist"),
		}))
		if err == nil {
			t.Fatal("Load() error = nil for missing token file, want error")
		}
		if !strings.Contains(err.Error(), "TRELLIS_ADMIN_TOKEN_FILE") {
			t.Fatalf("error = %q, want to name TRELLIS_ADMIN_TOKEN_FILE", err)
		}
	})
	t.Run("empty file", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "empty-token")
		if err := os.WriteFile(path, []byte(" \n\t "), 0o600); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}
		_, err := config.Load(fakeEnv(map[string]string{
			"TRELLIS_ADMIN_TOKEN_FILE": path,
		}))
		if err == nil {
			t.Fatal("Load() error = nil for empty token file, want error")
		}
		if !strings.Contains(err.Error(), "TRELLIS_ADMIN_TOKEN_FILE") {
			t.Fatalf("error = %q, want to name TRELLIS_ADMIN_TOKEN_FILE", err)
		}
	})
	t.Run("invalid file token", func(t *testing.T) {
		t.Parallel()
		secret := "not-a-valid-token"
		path := filepath.Join(t.TempDir(), "bad-token")
		if err := os.WriteFile(path, []byte(secret+"\n"), 0o600); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}
		_, err := config.Load(fakeEnv(map[string]string{
			"TRELLIS_ADMIN_TOKEN_FILE": path,
		}))
		if err == nil {
			t.Fatal("Load() error = nil for invalid token file, want error")
		}
		if !strings.Contains(err.Error(), "TRELLIS_ADMIN_TOKEN_FILE") {
			t.Fatalf("error = %q, want to name TRELLIS_ADMIN_TOKEN_FILE", err)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error = %q, leaked token value", err)
		}
	})
}
