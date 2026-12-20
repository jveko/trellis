package config_test

import (
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jveko/trellis/internal/config"
)

func fakeEnv(vals map[string]string) func(string) string {
	return func(key string) string { return vals[key] }
}

func TestLoadDefaults(t *testing.T) {
	t.Parallel()
	cfg, err := config.Load(fakeEnv(nil))
	if err != nil {
		t.Fatalf("Load() error = %v, want nil", err)
	}
	if cfg.Addr != ":8080" {
		t.Fatalf("Addr = %q, want :8080", cfg.Addr)
	}
	if cfg.LogLevel != slog.LevelInfo {
		t.Fatalf("LogLevel = %v, want info", cfg.LogLevel)
	}
	if cfg.LogFormat != "text" {
		t.Fatalf("LogFormat = %q, want text", cfg.LogFormat)
	}
	if cfg.ShutdownTimeout != 5*time.Second {
		t.Fatalf("ShutdownTimeout = %v, want 5s", cfg.ShutdownTimeout)
	}
	if cfg.AllowPrivateIPs {
		t.Fatal("AllowPrivateIPs = true, want false")
	}
	if cfg.SearchTimeout != 10*time.Second {
		t.Fatalf("SearchTimeout = %v, want 10s", cfg.SearchTimeout)
	}
	if cfg.ExtractTimeout != 25*time.Second {
		t.Fatalf("ExtractTimeout = %v, want 25s", cfg.ExtractTimeout)
	}
	if cfg.SearchCacheTTL != 60*time.Second {
		t.Fatalf("SearchCacheTTL = %v, want 60s", cfg.SearchCacheTTL)
	}
	if cfg.ExtractCacheTTL != 5*time.Minute {
		t.Fatalf("ExtractCacheTTL = %v, want 5m", cfg.ExtractCacheTTL)
	}
	if cfg.CacheCapacity != 4096 {
		t.Fatalf("CacheCapacity = %d, want 4096", cfg.CacheCapacity)
	}
	if cfg.MaxBodyBytes != 1<<20 {
		t.Fatalf("MaxBodyBytes = %d, want %d", cfg.MaxBodyBytes, 1<<20)
	}
	if cfg.KeyReenableAfter != 24*time.Hour {
		t.Fatalf("KeyReenableAfter = %v, want 24h", cfg.KeyReenableAfter)
	}
	if cfg.XaiModel != "grok-4.7" {
		t.Fatalf("XaiModel = %q, want grok-4.7", cfg.XaiModel)
	}
	if cfg.NewAPIModel != "gpt-6.1-sol" {
		t.Fatalf("NewAPIModel = %q, want gpt-6.1-sol", cfg.NewAPIModel)
	}
	if cfg.DBPath != "trellis.db" {
		t.Fatalf("DBPath = %q, want trellis.db", cfg.DBPath)
	}
	if cfg.RequireAuth {
		t.Fatal("RequireAuth = true, want false")
	}
	if cfg.JinaKeyless || cfg.ArxivEnabled || cfg.PubmedEnabled {
		t.Fatalf("new provider toggles = jina:%v arxiv:%v pubmed:%v, want all false",
			cfg.JinaKeyless, cfg.ArxivEnabled, cfg.PubmedEnabled)
	}
	if cfg.BrightDataZone != "" || cfg.PubmedTool != "trellis" || cfg.PubmedEmail != "" {
		t.Fatalf("new provider settings = zone:%q tool:%q email:%q, want empty/trellis/empty",
			cfg.BrightDataZone, cfg.PubmedTool, cfg.PubmedEmail)
	}
	if cfg.SearxngUsername != "" || cfg.SearxngPassword != "" || cfg.SearxngLanguage != "" ||
		cfg.SearxngSafeSearch != 0 {
		t.Fatalf("searxng auth/language = user:%q pass:%q lang:%q safesearch:%d, want empty/0",
			cfg.SearxngUsername, cfg.SearxngPassword, cfg.SearxngLanguage, cfg.SearxngSafeSearch)
	}
	if want := []string{"general"}; !reflect.DeepEqual(cfg.SearxngCategories, want) {
		t.Fatalf("SearxngCategories = %#v, want %#v", cfg.SearxngCategories, want)
	}
	if cfg.SearxngMaxPages != 2 {
		t.Fatalf("SearxngMaxPages = %d, want 2", cfg.SearxngMaxPages)
	}
	if cfg.TokenRPMLimit != 60 {
		t.Fatalf("TokenRPMLimit = %d, want 60", cfg.TokenRPMLimit)
	}
	if cfg.TokenDailyLimit != 0 {
		t.Fatalf("TokenDailyLimit = %d, want 0", cfg.TokenDailyLimit)
	}
	if cfg.ExtractMaxTotalChars != 100000 {
		t.Fatalf("ExtractMaxTotalChars = %d, want 100000", cfg.ExtractMaxTotalChars)
	}
	if cfg.NativeAllowedDomains != nil {
		t.Fatalf("NativeAllowedDomains = %#v, want nil", cfg.NativeAllowedDomains)
	}
	if want := []string{"epochal", "exa", "firecrawl", "parallel", "perplexity", "linkup", "kagi", "serper", "serpapi", "tavily", "brave", "you", "searxng", "arxiv", "semantic_scholar", "pubmed", "jina", "nimble", "brightdata", "apify", "newapi", "xai"}; !reflect.DeepEqual(cfg.ProviderPriority, want) {
		t.Fatalf("ProviderPriority = %#v, want %#v", cfg.ProviderPriority, want)
	}
	if want := []string{"firecrawl", "parallel", "you", "nimble", "brightdata", "jina", "exa", "epochal", "tavily", "apify", "linkup", "kagi", "perplexity"}; !reflect.DeepEqual(cfg.ExtractPriority, want) {
		t.Fatalf("ExtractPriority = %#v, want %#v", cfg.ExtractPriority, want)
	}
	if cfg.StateFlushInterval != 10*time.Second {
		t.Fatalf("StateFlushInterval = %v, want 10s", cfg.StateFlushInterval)
	}
	if cfg.RequestLogRetention != 720*time.Hour {
		t.Fatalf("RequestLogRetention = %v, want 720h", cfg.RequestLogRetention)
	}
	if cfg.RequestLogMaxRows != 100000 {
		t.Fatalf("RequestLogMaxRows = %d, want 100000", cfg.RequestLogMaxRows)
	}
	if cfg.CursorSecret != "" {
		t.Fatalf("CursorSecret = %q, want empty", cfg.CursorSecret)
	}
	if cfg.ResearchPageSize != 5 {
		t.Fatalf("ResearchPageSize = %d, want 5", cfg.ResearchPageSize)
	}
	for _, pv := range providerViews {
		if cost, ok := cfg.ProviderCosts[pv.name]; !ok || cost != 0 {
			t.Fatalf("ProviderCosts[%q] = (%v, %v), want (0, true)", pv.name, cost, ok)
		}
		if weight, ok := cfg.ProviderWeights[pv.name]; !ok || weight != 1 {
			t.Fatalf("ProviderWeights[%q] = (%v, %v), want (1, true)", pv.name, weight, ok)
		}
	}
	if len(cfg.ProviderCosts) != len(providerViews) || len(cfg.ProviderWeights) != len(providerViews) {
		t.Fatalf("len(ProviderCosts)=%d len(ProviderWeights)=%d, want %d each",
			len(cfg.ProviderCosts), len(cfg.ProviderWeights), len(providerViews))
	}
	for _, pv := range providerViews {
		pc := pv.get(cfg)
		if pc.APIKeys != nil {
			t.Fatalf("%s.APIKeys = %#v, want nil", pv.name, pc.APIKeys)
		}
		if pc.BaseURL != "" {
			t.Fatalf("%s.BaseURL = %q, want empty", pv.name, pc.BaseURL)
		}
	}
}

func TestLoadOverridesAllFields(t *testing.T) {
	t.Parallel()
	getenv := fakeEnv(map[string]string{
		"TRELLIS_ADDR":                      " :9090 ",
		"TRELLIS_LOG_LEVEL":                 "debug",
		"TRELLIS_LOG_FORMAT":                " JSON ",
		"TRELLIS_SHUTDOWN_TIMEOUT":          "10s",
		"TRELLIS_ALLOW_PRIVATE_IPS":         "true",
		"TRELLIS_SEARCH_TIMEOUT":            "2s",
		"TRELLIS_EXTRACT_TIMEOUT":           "3s",
		"TRELLIS_SEARCH_CACHE_TTL":          "30s",
		"TRELLIS_EXTRACT_CACHE_TTL":         "1m",
		"TRELLIS_CACHE_CAPACITY":            "128",
		"TRELLIS_MAX_BODY_BYTES":            "65536",
		"TRELLIS_KEY_REENABLE_AFTER":        " 48h ",
		"TRELLIS_XAI_MODEL":                 " grok-custom ",
		"TRELLIS_NEWAPI_MODEL":              " gpt-custom ",
		"TRELLIS_DB_PATH":                   " /var/lib/trellis/keys.db ",
		"TRELLIS_REQUIRE_AUTH":              "true",
		"TRELLIS_JINA_KEYLESS":              "true",
		"TRELLIS_ARXIV_ENABLED":             "true",
		"TRELLIS_PUBMED_ENABLED":            "true",
		"TRELLIS_BRIGHTDATA_ZONE":           " zone-custom ",
		"TRELLIS_PUBMED_TOOL":               " trellis-test ",
		"TRELLIS_PUBMED_EMAIL":              " ops@example.com ",
		"TRELLIS_SEARXNG_USERNAME":          " searx-user ",
		"TRELLIS_SEARXNG_PASSWORD":          " searx-pass ",
		"TRELLIS_SEARXNG_CATEGORIES":        " General , News ,, ",
		"TRELLIS_SEARXNG_LANGUAGE":          " fr ",
		"TRELLIS_SEARXNG_SAFESEARCH":        "2",
		"TRELLIS_SEARXNG_MAX_PAGES":         "5",
		"TRELLIS_TOKEN_RPM":                 "123",
		"TRELLIS_TOKEN_DAILY_LIMIT":         "456",
		"TRELLIS_EXTRACT_MAX_TOTAL_CHARS":   "12345",
		"TRELLIS_NATIVE_ALLOWED_DOMAINS":    " Example.COM , *.CDN.Example.com ,, ",
		"TRELLIS_PROVIDER_PRIORITY":         " EXA, tavily ,exa,,brave ",
		"TRELLIS_EXTRACT_PRIORITY":          " EXA, tavily ,exa,,native ",
		"TRELLIS_STATE_FLUSH_INTERVAL":      "5s",
		"TRELLIS_REQUEST_LOG_RETENTION":     "48h",
		"TRELLIS_REQUEST_LOG_MAX_ROWS":      "500",
		"TRELLIS_CURSOR_SECRET":             " cursor-secret ",
		"TRELLIS_RESEARCH_PAGE_SIZE":        "10",
		"TRELLIS_TAVILY_COST":               "0.01",
		"TRELLIS_TAVILY_WEIGHT":             "1.5",
		"TRELLIS_FIRECRAWL_COST":            "0.02",
		"TRELLIS_FIRECRAWL_WEIGHT":          "2.5",
		"TRELLIS_EXA_COST":                  "0.03",
		"TRELLIS_EXA_WEIGHT":                "3.5",
		"TRELLIS_EPOCHAL_COST":              "0.22",
		"TRELLIS_EPOCHAL_WEIGHT":            "22.5",
		"TRELLIS_XAI_COST":                  "0.04",
		"TRELLIS_XAI_WEIGHT":                "4.5",
		"TRELLIS_BRAVE_COST":                "0.05",
		"TRELLIS_BRAVE_WEIGHT":              "5.5",
		"TRELLIS_PARALLEL_COST":             "0.06",
		"TRELLIS_PARALLEL_WEIGHT":           "6.5",
		"TRELLIS_PERPLEXITY_COST":           "0.07",
		"TRELLIS_PERPLEXITY_WEIGHT":         "7.5",
		"TRELLIS_YOU_COST":                  "0.08",
		"TRELLIS_YOU_WEIGHT":                "8.5",
		"TRELLIS_LINKUP_COST":               "0.09",
		"TRELLIS_LINKUP_WEIGHT":             "9.5",
		"TRELLIS_KAGI_COST":                 "0.10",
		"TRELLIS_KAGI_WEIGHT":               "10.5",
		"TRELLIS_SERPER_COST":               "0.11",
		"TRELLIS_SERPER_WEIGHT":             "11.5",
		"TRELLIS_SERPAPI_COST":              "0.12",
		"TRELLIS_SERPAPI_WEIGHT":            "12.5",
		"TRELLIS_JINA_COST":                 "0.13",
		"TRELLIS_JINA_WEIGHT":               "13.5",
		"TRELLIS_NIMBLE_COST":               "0.14",
		"TRELLIS_NIMBLE_WEIGHT":             "14.5",
		"TRELLIS_BRIGHTDATA_COST":           "0.15",
		"TRELLIS_BRIGHTDATA_WEIGHT":         "15.5",
		"TRELLIS_APIFY_COST":                "0.16",
		"TRELLIS_APIFY_WEIGHT":              "16.5",
		"TRELLIS_NEWAPI_COST":               "0.17",
		"TRELLIS_NEWAPI_WEIGHT":             "17.5",
		"TRELLIS_SEARXNG_COST":              "0.18",
		"TRELLIS_SEARXNG_WEIGHT":            "18.5",
		"TRELLIS_SEMANTIC_SCHOLAR_COST":     "0.19",
		"TRELLIS_SEMANTIC_SCHOLAR_WEIGHT":   "19.5",
		"TRELLIS_ARXIV_COST":                "0.20",
		"TRELLIS_ARXIV_WEIGHT":              "20.5",
		"TRELLIS_PUBMED_COST":               "0.21",
		"TRELLIS_PUBMED_WEIGHT":             "21.5",
		"TRELLIS_TAVILY_API_KEY":            " tk1 ",
		"TRELLIS_TAVILY_BASE_URL":           " https://tavily.example/api ",
		"TRELLIS_FIRECRAWL_API_KEY":         " fc1 ",
		"TRELLIS_FIRECRAWL_API_KEYS":        " fc2, fc1 ",
		"TRELLIS_FIRECRAWL_BASE_URL":        " https://firecrawl.example ",
		"TRELLIS_EXA_API_KEYS":              " ex1 , ex2 ",
		"TRELLIS_EXA_BASE_URL":              " https://exa.example ",
		"TRELLIS_EPOCHAL_API_KEYS":          " ep1 , ep2 ",
		"TRELLIS_EPOCHAL_BASE_URL":          " https://epochal.example ",
		"TRELLIS_XAI_API_KEY":               " x1 ",
		"TRELLIS_XAI_API_KEYS":              " x2, x1 ",
		"TRELLIS_XAI_BASE_URL":              " https://xai.example/v1 ",
		"TRELLIS_BRAVE_API_KEY":             " br1 ",
		"TRELLIS_BRAVE_API_KEYS":            " br2 , br1 ",
		"TRELLIS_BRAVE_BASE_URL":            "\thttps://brave.example\n",
		"TRELLIS_PARALLEL_API_KEY":          " pl1 ",
		"TRELLIS_PARALLEL_API_KEYS":         " pl2 , pl1 ",
		"TRELLIS_PARALLEL_BASE_URL":         " https://parallel.example/v1 ",
		"TRELLIS_PERPLEXITY_API_KEY":        " pp1 ",
		"TRELLIS_PERPLEXITY_API_KEYS":       " pp2 , pp1 ",
		"TRELLIS_PERPLEXITY_BASE_URL":       " https://perplexity.example ",
		"TRELLIS_YOU_API_KEY":               " y1 ",
		"TRELLIS_YOU_API_KEYS":              " y2, y1 ",
		"TRELLIS_YOU_BASE_URL":              "\thttps://you.example\n",
		"TRELLIS_LINKUP_API_KEYS":           " lk2 , lk1 ",
		"TRELLIS_LINKUP_BASE_URL":           " https://linkup.example ",
		"TRELLIS_KAGI_API_KEY":              " kg1 ",
		"TRELLIS_KAGI_API_KEYS":             " kg2, kg1 ",
		"TRELLIS_KAGI_BASE_URL":             " https://kagi.example ",
		"TRELLIS_SERPER_API_KEYS":           " sp2 , sp1 ",
		"TRELLIS_SERPER_BASE_URL":           " https://serper.example ",
		"TRELLIS_SERPAPI_API_KEY":           " sa1 ",
		"TRELLIS_SERPAPI_API_KEYS":          " sa2, sa1 ",
		"TRELLIS_SERPAPI_BASE_URL":          " https://serpapi.example ",
		"TRELLIS_JINA_API_KEYS":             " jn2 , jn1 ",
		"TRELLIS_JINA_BASE_URL":             " https://jina.example ",
		"TRELLIS_NIMBLE_API_KEY":            " nm1 ",
		"TRELLIS_NIMBLE_API_KEYS":           " nm2, nm1 ",
		"TRELLIS_NIMBLE_BASE_URL":           " https://nimble.example ",
		"TRELLIS_BRIGHTDATA_API_KEYS":       " bd2 , bd1 ",
		"TRELLIS_BRIGHTDATA_BASE_URL":       " https://brightdata.example ",
		"TRELLIS_APIFY_API_KEY":             " ap1 ",
		"TRELLIS_APIFY_API_KEYS":            " ap2, ap1 ",
		"TRELLIS_APIFY_BASE_URL":            " https://apify.example ",
		"TRELLIS_NEWAPI_API_KEY":            " nw1 ",
		"TRELLIS_NEWAPI_API_KEYS":           " nw2 , nw1 ",
		"TRELLIS_NEWAPI_BASE_URL":           " https://newapi.example/v1 ",
		"TRELLIS_SEARXNG_API_KEY":           " sx1 ",
		"TRELLIS_SEARXNG_API_KEYS":          " sx2 , sx1 ",
		"TRELLIS_SEARXNG_BASE_URL":          " https://searxng.example ",
		"TRELLIS_SEMANTIC_SCHOLAR_API_KEY":  " ss1 ",
		"TRELLIS_SEMANTIC_SCHOLAR_API_KEYS": " ss2 , ss1 ",
		"TRELLIS_SEMANTIC_SCHOLAR_BASE_URL": " https://semantic.example ",
		"TRELLIS_ARXIV_API_KEY":             " ax1 ",
		"TRELLIS_ARXIV_API_KEYS":            " ax2, ax1 ",
		"TRELLIS_ARXIV_BASE_URL":            " https://arxiv.example ",
		"TRELLIS_PUBMED_API_KEY":            " pm1 ",
		"TRELLIS_PUBMED_API_KEYS":           " pm2, pm1 ",
		"TRELLIS_PUBMED_BASE_URL":           " https://pubmed.example ",
		"TRELLIS_UNRELATED_ENVIRONMENT":     "ignored",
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
	if cfg.XaiModel != "grok-custom" {
		t.Fatalf("XaiModel = %q, want grok-custom", cfg.XaiModel)
	}
	if cfg.NewAPIModel != "gpt-custom" {
		t.Fatalf("NewAPIModel = %q, want gpt-custom", cfg.NewAPIModel)
	}
	if cfg.DBPath != "/var/lib/trellis/keys.db" {
		t.Fatalf("DBPath = %q, want trimmed /var/lib/trellis/keys.db", cfg.DBPath)
	}
	if !cfg.RequireAuth {
		t.Fatal("RequireAuth = false, want true")
	}
	if !cfg.JinaKeyless || !cfg.ArxivEnabled || !cfg.PubmedEnabled {
		t.Fatalf("new provider toggles = jina:%v arxiv:%v pubmed:%v, want all true",
			cfg.JinaKeyless, cfg.ArxivEnabled, cfg.PubmedEnabled)
	}
	if cfg.BrightDataZone != "zone-custom" || cfg.PubmedTool != "trellis-test" || cfg.PubmedEmail != "ops@example.com" {
		t.Fatalf("new provider settings = zone:%q tool:%q email:%q, want zone-custom/trellis-test/ops@example.com",
			cfg.BrightDataZone, cfg.PubmedTool, cfg.PubmedEmail)
	}
	if cfg.SearxngUsername != "searx-user" || cfg.SearxngPassword != "searx-pass" ||
		cfg.SearxngLanguage != "fr" || cfg.SearxngSafeSearch != 2 {
		t.Fatalf("searxng auth/language = user:%q pass:%q lang:%q safesearch:%d, want searx-user/searx-pass/fr/2",
			cfg.SearxngUsername, cfg.SearxngPassword, cfg.SearxngLanguage, cfg.SearxngSafeSearch)
	}
	if want := []string{"general", "news"}; !reflect.DeepEqual(cfg.SearxngCategories, want) {
		t.Fatalf("SearxngCategories = %#v, want %#v", cfg.SearxngCategories, want)
	}
	if cfg.SearxngMaxPages != 5 {
		t.Fatalf("SearxngMaxPages = %d, want 5", cfg.SearxngMaxPages)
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
	if want := []string{"exa", "tavily", "brave"}; !reflect.DeepEqual(cfg.ProviderPriority, want) {
		t.Fatalf("ProviderPriority = %#v, want %#v", cfg.ProviderPriority, want)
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
	if cfg.ResearchPageSize != 10 {
		t.Fatalf("ResearchPageSize = %d, want 10", cfg.ResearchPageSize)
	}
	wantCosts := map[string]float64{
		"tavily":           0.01,
		"firecrawl":        0.02,
		"exa":              0.03,
		"epochal":          0.22,
		"xai":              0.04,
		"brave":            0.05,
		"parallel":         0.06,
		"perplexity":       0.07,
		"you":              0.08,
		"linkup":           0.09,
		"kagi":             0.10,
		"serper":           0.11,
		"serpapi":          0.12,
		"jina":             0.13,
		"nimble":           0.14,
		"brightdata":       0.15,
		"apify":            0.16,
		"newapi":           0.17,
		"searxng":          0.18,
		"semantic_scholar": 0.19,
		"arxiv":            0.20,
		"pubmed":           0.21,
	}
	if !reflect.DeepEqual(cfg.ProviderCosts, wantCosts) {
		t.Fatalf("ProviderCosts = %#v, want %#v", cfg.ProviderCosts, wantCosts)
	}
	wantWeights := map[string]float64{
		"tavily":           1.5,
		"firecrawl":        2.5,
		"exa":              3.5,
		"epochal":          22.5,
		"xai":              4.5,
		"brave":            5.5,
		"parallel":         6.5,
		"perplexity":       7.5,
		"you":              8.5,
		"linkup":           9.5,
		"kagi":             10.5,
		"serper":           11.5,
		"serpapi":          12.5,
		"jina":             13.5,
		"nimble":           14.5,
		"brightdata":       15.5,
		"apify":            16.5,
		"newapi":           17.5,
		"searxng":          18.5,
		"semantic_scholar": 19.5,
		"arxiv":            20.5,
		"pubmed":           21.5,
	}
	if !reflect.DeepEqual(cfg.ProviderWeights, wantWeights) {
		t.Fatalf("ProviderWeights = %#v, want %#v", cfg.ProviderWeights, wantWeights)
	}
	if !reflect.DeepEqual(cfg.Tavily.APIKeys, []string{"tk1"}) {
		t.Fatalf("Tavily.APIKeys = %#v, want [tk1]", cfg.Tavily.APIKeys)
	}
	if cfg.Tavily.BaseURL != "https://tavily.example/api" {
		t.Fatalf("Tavily.BaseURL = %q, want trimmed URL", cfg.Tavily.BaseURL)
	}
	if !reflect.DeepEqual(cfg.Firecrawl.APIKeys, []string{"fc1", "fc2"}) {
		t.Fatalf("Firecrawl.APIKeys = %#v, want [fc1 fc2]", cfg.Firecrawl.APIKeys)
	}
	if cfg.Firecrawl.BaseURL != "https://firecrawl.example" {
		t.Fatalf("Firecrawl.BaseURL = %q, want trimmed URL", cfg.Firecrawl.BaseURL)
	}
	if !reflect.DeepEqual(cfg.Exa.APIKeys, []string{"ex1", "ex2"}) {
		t.Fatalf("Exa.APIKeys = %#v, want [ex1 ex2]", cfg.Exa.APIKeys)
	}
	if cfg.Exa.BaseURL != "https://exa.example" {
		t.Fatalf("Exa.BaseURL = %q, want trimmed URL", cfg.Exa.BaseURL)
	}
	if !reflect.DeepEqual(cfg.Epochal.APIKeys, []string{"ep1", "ep2"}) {
		t.Fatalf("Epochal.APIKeys = %#v, want [ep1 ep2]", cfg.Epochal.APIKeys)
	}
	if cfg.Epochal.BaseURL != "https://epochal.example" {
		t.Fatalf("Epochal.BaseURL = %q, want trimmed URL", cfg.Epochal.BaseURL)
	}
	if !reflect.DeepEqual(cfg.Xai.APIKeys, []string{"x1", "x2"}) {
		t.Fatalf("Xai.APIKeys = %#v, want [x1 x2]", cfg.Xai.APIKeys)
	}
	if cfg.Xai.BaseURL != "https://xai.example/v1" {
		t.Fatalf("Xai.BaseURL = %q, want trimmed URL", cfg.Xai.BaseURL)
	}
	if !reflect.DeepEqual(cfg.Brave.APIKeys, []string{"br1", "br2"}) {
		t.Fatalf("Brave.APIKeys = %#v, want [br1 br2]", cfg.Brave.APIKeys)
	}
	if cfg.Brave.BaseURL != "https://brave.example" {
		t.Fatalf("Brave.BaseURL = %q, want trimmed URL", cfg.Brave.BaseURL)
	}
	if !reflect.DeepEqual(cfg.Parallel.APIKeys, []string{"pl1", "pl2"}) {
		t.Fatalf("Parallel.APIKeys = %#v, want [pl1 pl2]", cfg.Parallel.APIKeys)
	}
	if cfg.Parallel.BaseURL != "https://parallel.example/v1" {
		t.Fatalf("Parallel.BaseURL = %q, want trimmed URL", cfg.Parallel.BaseURL)
	}
	if !reflect.DeepEqual(cfg.Perplexity.APIKeys, []string{"pp1", "pp2"}) {
		t.Fatalf("Perplexity.APIKeys = %#v, want [pp1 pp2]", cfg.Perplexity.APIKeys)
	}
	if cfg.Perplexity.BaseURL != "https://perplexity.example" {
		t.Fatalf("Perplexity.BaseURL = %q, want trimmed URL", cfg.Perplexity.BaseURL)
	}
	if !reflect.DeepEqual(cfg.You.APIKeys, []string{"y1", "y2"}) {
		t.Fatalf("You.APIKeys = %#v, want [y1 y2]", cfg.You.APIKeys)
	}
	if cfg.You.BaseURL != "https://you.example" {
		t.Fatalf("You.BaseURL = %q, want trimmed URL", cfg.You.BaseURL)
	}
	wantNewProviders := map[string]struct {
		keys []string
		url  string
	}{
		"linkup":           {keys: []string{"lk2", "lk1"}, url: "https://linkup.example"},
		"kagi":             {keys: []string{"kg1", "kg2"}, url: "https://kagi.example"},
		"serper":           {keys: []string{"sp2", "sp1"}, url: "https://serper.example"},
		"serpapi":          {keys: []string{"sa1", "sa2"}, url: "https://serpapi.example"},
		"jina":             {keys: []string{"jn2", "jn1"}, url: "https://jina.example"},
		"nimble":           {keys: []string{"nm1", "nm2"}, url: "https://nimble.example"},
		"brightdata":       {keys: []string{"bd2", "bd1"}, url: "https://brightdata.example"},
		"apify":            {keys: []string{"ap1", "ap2"}, url: "https://apify.example"},
		"newapi":           {keys: []string{"nw1", "nw2"}, url: "https://newapi.example/v1"},
		"searxng":          {keys: []string{"sx1", "sx2"}, url: "https://searxng.example"},
		"semantic_scholar": {keys: []string{"ss1", "ss2"}, url: "https://semantic.example"},
		"arxiv":            {keys: []string{"ax1", "ax2"}, url: "https://arxiv.example"},
		"pubmed":           {keys: []string{"pm1", "pm2"}, url: "https://pubmed.example"},
	}
	for _, pv := range providerViews {
		want, ok := wantNewProviders[pv.name]
		if !ok {
			continue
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
	defaultPriority := []string{"epochal", "exa", "firecrawl", "parallel", "perplexity", "linkup", "kagi", "serper", "serpapi", "tavily", "brave", "you", "searxng", "arxiv", "semantic_scholar", "pubmed", "jina", "nimble", "brightdata", "apify", "newapi", "xai"}
	tests := []struct {
		name string
		raw  string
		want []string
	}{
		{name: "trims lowercases dedupes skips blanks", raw: " EXA, tavily ,exa,,brave ", want: []string{"exa", "tavily", "brave"}},
		{name: "single provider", raw: " Brave ", want: []string{"brave"}},
		{name: "explicit env replaces default order", raw: "brave,tavily,exa", want: []string{"brave", "tavily", "exa"}},
		{name: "new providers accepted", raw: " Parallel , PERPLEXITY, you ", want: []string{"parallel", "perplexity", "you"}},
		{name: "all additional providers accepted", raw: " epochal, linkup,KAGI,serper,serpapi,jina,nimble,brightdata,apify,newapi,searxng,arxiv,semantic_scholar,pubmed ", want: []string{"epochal", "linkup", "kagi", "serper", "serpapi", "jina", "nimble", "brightdata", "apify", "newapi", "searxng", "arxiv", "semantic_scholar", "pubmed"}},
		{name: "blank env yields default", raw: "   ", want: defaultPriority},
		{name: "empty env yields default", raw: "", want: defaultPriority},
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
		{name: "commas only", raw: ",,,", wantPart: "at least one provider"},
		{name: "blank items only", raw: " , , ", wantPart: "at least one provider"},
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
	defaultPriority := []string{"firecrawl", "parallel", "you", "nimble", "brightdata", "jina", "exa", "epochal", "tavily", "apify", "linkup", "kagi", "perplexity"}
	tests := []struct {
		name string
		raw  string
		want []string
	}{
		{name: "trims lowercases dedupes and allows native", raw: " Native, Firecrawl ,native,, EXA ", want: []string{"native", "firecrawl", "exa"}},
		{name: "single extract provider", raw: " Tavily ", want: []string{"tavily"}},
		{name: "explicit env replaces default order", raw: "perplexity,tavily,native", want: []string{"perplexity", "tavily", "native"}},
		{name: "all extract providers accepted", raw: "native,firecrawl,tavily,exa,epochal,you,parallel,nimble,brightdata,apify,jina,linkup,kagi,perplexity", want: []string{"native", "firecrawl", "tavily", "exa", "epochal", "you", "parallel", "nimble", "brightdata", "apify", "jina", "linkup", "kagi", "perplexity"}},
		{name: "blank env yields default", raw: "   ", want: defaultPriority},
		{name: "empty env yields default", raw: "", want: defaultPriority},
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
		{name: "unknown provider", raw: "firecrawl,nope", wantPart: "unknown provider"},
		{name: "unknown provider mixed case", raw: "tavily,NOTREAL", wantPart: "notreal"},
		{name: "search-only provider rejected", raw: "brave", wantPart: `unknown provider "brave"`},
		{name: "commas only", raw: ",,,", wantPart: "at least one provider"},
		{name: "blank items only", raw: " , , ", wantPart: "at least one provider"},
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
	{name: "xai", singular: "TRELLIS_XAI_API_KEY", plural: "TRELLIS_XAI_API_KEYS", costEnv: "TRELLIS_XAI_COST", weightEnv: "TRELLIS_XAI_WEIGHT", get: func(c config.Config) config.ProviderConfig { return c.Xai }},
	{name: "brave", singular: "TRELLIS_BRAVE_API_KEY", plural: "TRELLIS_BRAVE_API_KEYS", costEnv: "TRELLIS_BRAVE_COST", weightEnv: "TRELLIS_BRAVE_WEIGHT", get: func(c config.Config) config.ProviderConfig { return c.Brave }},
	{name: "parallel", singular: "TRELLIS_PARALLEL_API_KEY", plural: "TRELLIS_PARALLEL_API_KEYS", costEnv: "TRELLIS_PARALLEL_COST", weightEnv: "TRELLIS_PARALLEL_WEIGHT", get: func(c config.Config) config.ProviderConfig { return c.Parallel }},
	{name: "perplexity", singular: "TRELLIS_PERPLEXITY_API_KEY", plural: "TRELLIS_PERPLEXITY_API_KEYS", costEnv: "TRELLIS_PERPLEXITY_COST", weightEnv: "TRELLIS_PERPLEXITY_WEIGHT", get: func(c config.Config) config.ProviderConfig { return c.Perplexity }},
	{name: "you", singular: "TRELLIS_YOU_API_KEY", plural: "TRELLIS_YOU_API_KEYS", costEnv: "TRELLIS_YOU_COST", weightEnv: "TRELLIS_YOU_WEIGHT", get: func(c config.Config) config.ProviderConfig { return c.You }},
	{name: "linkup", singular: "TRELLIS_LINKUP_API_KEY", plural: "TRELLIS_LINKUP_API_KEYS", costEnv: "TRELLIS_LINKUP_COST", weightEnv: "TRELLIS_LINKUP_WEIGHT", get: func(c config.Config) config.ProviderConfig { return c.Linkup }},
	{name: "kagi", singular: "TRELLIS_KAGI_API_KEY", plural: "TRELLIS_KAGI_API_KEYS", costEnv: "TRELLIS_KAGI_COST", weightEnv: "TRELLIS_KAGI_WEIGHT", get: func(c config.Config) config.ProviderConfig { return c.Kagi }},
	{name: "serper", singular: "TRELLIS_SERPER_API_KEY", plural: "TRELLIS_SERPER_API_KEYS", costEnv: "TRELLIS_SERPER_COST", weightEnv: "TRELLIS_SERPER_WEIGHT", get: func(c config.Config) config.ProviderConfig { return c.Serper }},
	{name: "serpapi", singular: "TRELLIS_SERPAPI_API_KEY", plural: "TRELLIS_SERPAPI_API_KEYS", costEnv: "TRELLIS_SERPAPI_COST", weightEnv: "TRELLIS_SERPAPI_WEIGHT", get: func(c config.Config) config.ProviderConfig { return c.SerpAPI }},
	{name: "jina", singular: "TRELLIS_JINA_API_KEY", plural: "TRELLIS_JINA_API_KEYS", costEnv: "TRELLIS_JINA_COST", weightEnv: "TRELLIS_JINA_WEIGHT", get: func(c config.Config) config.ProviderConfig { return c.Jina }},
	{name: "nimble", singular: "TRELLIS_NIMBLE_API_KEY", plural: "TRELLIS_NIMBLE_API_KEYS", costEnv: "TRELLIS_NIMBLE_COST", weightEnv: "TRELLIS_NIMBLE_WEIGHT", get: func(c config.Config) config.ProviderConfig { return c.Nimble }},
	{name: "brightdata", singular: "TRELLIS_BRIGHTDATA_API_KEY", plural: "TRELLIS_BRIGHTDATA_API_KEYS", costEnv: "TRELLIS_BRIGHTDATA_COST", weightEnv: "TRELLIS_BRIGHTDATA_WEIGHT", get: func(c config.Config) config.ProviderConfig { return c.BrightData }},
	{name: "apify", singular: "TRELLIS_APIFY_API_KEY", plural: "TRELLIS_APIFY_API_KEYS", costEnv: "TRELLIS_APIFY_COST", weightEnv: "TRELLIS_APIFY_WEIGHT", get: func(c config.Config) config.ProviderConfig { return c.Apify }},
	{name: "newapi", singular: "TRELLIS_NEWAPI_API_KEY", plural: "TRELLIS_NEWAPI_API_KEYS", costEnv: "TRELLIS_NEWAPI_COST", weightEnv: "TRELLIS_NEWAPI_WEIGHT", get: func(c config.Config) config.ProviderConfig { return c.NewAPI }},
	{name: "searxng", singular: "TRELLIS_SEARXNG_API_KEY", plural: "TRELLIS_SEARXNG_API_KEYS", costEnv: "TRELLIS_SEARXNG_COST", weightEnv: "TRELLIS_SEARXNG_WEIGHT", get: func(c config.Config) config.ProviderConfig { return c.Searxng }},
	{name: "semantic_scholar", singular: "TRELLIS_SEMANTIC_SCHOLAR_API_KEY", plural: "TRELLIS_SEMANTIC_SCHOLAR_API_KEYS", costEnv: "TRELLIS_SEMANTIC_SCHOLAR_COST", weightEnv: "TRELLIS_SEMANTIC_SCHOLAR_WEIGHT", get: func(c config.Config) config.ProviderConfig { return c.SemanticScholar }},
	{name: "arxiv", singular: "TRELLIS_ARXIV_API_KEY", plural: "TRELLIS_ARXIV_API_KEYS", costEnv: "TRELLIS_ARXIV_COST", weightEnv: "TRELLIS_ARXIV_WEIGHT", get: func(c config.Config) config.ProviderConfig { return c.Arxiv }},
	{name: "pubmed", singular: "TRELLIS_PUBMED_API_KEY", plural: "TRELLIS_PUBMED_API_KEYS", costEnv: "TRELLIS_PUBMED_COST", weightEnv: "TRELLIS_PUBMED_WEIGHT", get: func(c config.Config) config.ProviderConfig { return c.Pubmed }},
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

func TestNewAPILegacyEnvFallbacksAndPrecedence(t *testing.T) {
	t.Parallel()

	t.Run("legacy NEWAPI env fills missing TRELLIS config", func(t *testing.T) {
		t.Parallel()
		cfg, err := config.Load(fakeEnv(map[string]string{
			"NEWAPI_API_KEY":  " legacy-key ",
			"NEWAPI_BASE_URL": " https://legacy.example/v1 ",
		}))
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if !reflect.DeepEqual(cfg.NewAPI.APIKeys, []string{"legacy-key"}) {
			t.Fatalf("NewAPI.APIKeys = %#v, want [legacy-key]", cfg.NewAPI.APIKeys)
		}
		if cfg.NewAPI.BaseURL != "https://legacy.example/v1" {
			t.Fatalf("NewAPI.BaseURL = %q, want trimmed legacy URL", cfg.NewAPI.BaseURL)
		}
	})

	t.Run("TRELLIS NEWAPI env takes precedence", func(t *testing.T) {
		t.Parallel()
		cfg, err := config.Load(fakeEnv(map[string]string{
			"NEWAPI_API_KEY":          "legacy-key",
			"NEWAPI_BASE_URL":         "https://legacy.example/v1",
			"TRELLIS_NEWAPI_API_KEY":  "preferred-key",
			"TRELLIS_NEWAPI_BASE_URL": "https://preferred.example/v1",
		}))
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if !reflect.DeepEqual(cfg.NewAPI.APIKeys, []string{"preferred-key"}) {
			t.Fatalf("NewAPI.APIKeys = %#v, want [preferred-key]", cfg.NewAPI.APIKeys)
		}
		if cfg.NewAPI.BaseURL != "https://preferred.example/v1" {
			t.Fatalf("NewAPI.BaseURL = %q, want preferred URL", cfg.NewAPI.BaseURL)
		}
	})

	t.Run("blank TRELLIS NEWAPI values fall back", func(t *testing.T) {
		t.Parallel()
		cfg, err := config.Load(fakeEnv(map[string]string{
			"TRELLIS_NEWAPI_API_KEY":  "   ",
			"TRELLIS_NEWAPI_BASE_URL": "   ",
			"NEWAPI_API_KEY":          "legacy-key",
			"NEWAPI_BASE_URL":         "https://legacy.example/v1",
		}))
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if !reflect.DeepEqual(cfg.NewAPI.APIKeys, []string{"legacy-key"}) ||
			cfg.NewAPI.BaseURL != "https://legacy.example/v1" {
			t.Fatalf("NewAPI config = %+v, want legacy fallback values", cfg.NewAPI)
		}
	})
}

func TestProviderKeysWiredPerProvider(t *testing.T) {
	t.Parallel()
	cfg, err := config.Load(fakeEnv(map[string]string{
		"TRELLIS_TAVILY_API_KEY":     "t1",
		"TRELLIS_FIRECRAWL_API_KEY":  "f1",
		"TRELLIS_EXA_API_KEY":        "e1",
		"TRELLIS_EPOCHAL_API_KEY":    "ep1",
		"TRELLIS_XAI_API_KEY":        "x1",
		"TRELLIS_BRAVE_API_KEY":      "b1",
		"TRELLIS_PARALLEL_API_KEY":   "pa1",
		"TRELLIS_PERPLEXITY_API_KEY": "pe1",
		"TRELLIS_YOU_API_KEY":        "yo1",
	}))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if !reflect.DeepEqual(cfg.Tavily.APIKeys, []string{"t1"}) ||
		!reflect.DeepEqual(cfg.Firecrawl.APIKeys, []string{"f1"}) ||
		!reflect.DeepEqual(cfg.Exa.APIKeys, []string{"e1"}) ||
		!reflect.DeepEqual(cfg.Epochal.APIKeys, []string{"ep1"}) ||
		!reflect.DeepEqual(cfg.Xai.APIKeys, []string{"x1"}) ||
		!reflect.DeepEqual(cfg.Brave.APIKeys, []string{"b1"}) ||
		!reflect.DeepEqual(cfg.Parallel.APIKeys, []string{"pa1"}) ||
		!reflect.DeepEqual(cfg.Perplexity.APIKeys, []string{"pe1"}) ||
		!reflect.DeepEqual(cfg.You.APIKeys, []string{"yo1"}) {
		t.Fatalf("provider keys = tavily %v firecrawl %v exa %v epochal %v xai %v brave %v parallel %v perplexity %v you %v",
			cfg.Tavily.APIKeys, cfg.Firecrawl.APIKeys, cfg.Exa.APIKeys, cfg.Epochal.APIKeys, cfg.Xai.APIKeys, cfg.Brave.APIKeys,
			cfg.Parallel.APIKeys, cfg.Perplexity.APIKeys, cfg.You.APIKeys)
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
		{"TRELLIS_PUBMED_ENABLED", "maybe"},
		{"TRELLIS_SEARXNG_SAFESEARCH", "abc"},
		{"TRELLIS_SEARXNG_SAFESEARCH", "3"},
		{"TRELLIS_SEARXNG_MAX_PAGES", "abc"},
		{"TRELLIS_SEARXNG_MAX_PAGES", "0"},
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
		{"TRELLIS_TOKEN_RPM", "0"},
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

func TestDBPathEmptyEnvUsesDefault(t *testing.T) {
	t.Parallel()
	for _, value := range []string{"", "   ", "\t\n"} {
		cfg, err := config.Load(fakeEnv(map[string]string{"TRELLIS_DB_PATH": value}))
		if err != nil {
			t.Fatalf("Load(TRELLIS_DB_PATH=%q) error = %v", value, err)
		}
		if cfg.DBPath != "trellis.db" {
			t.Fatalf("DBPath for %q = %q, want trellis.db", value, cfg.DBPath)
		}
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
