// Package tavily implements the Tavily search and extract provider.
package tavily

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/keypool"
	"github.com/jveko/trellis/internal/provider"
)

// tavilyKeyQuota reports per-account plan/paygo usage limits as key-scoped
// exhaustion; a 429 rate limit remains handled by the team cooldown path.
func tavilyKeyQuota(status int, _ []byte) bool {
	return status == statusTavilyPlanLimit || status == statusTavilyPaygoLimit
}

const (
	// DefaultBaseURL is the production Tavily API endpoint.
	DefaultBaseURL         = "https://api.tavily.com"
	defaultMaxResults      = 10
	maxSearchResults       = 20
	defaultMaxChars        = 8000
	searchMaxAttempts      = 3
	extractMaxAttempts     = 2
	defaultMapResults      = 50
	maxIncludeDomains      = 300
	maxExcludeDomains      = 150
	statusTavilyPlanLimit  = 432
	statusTavilyPaygoLimit = 433
	statusTavilyFull       = 434
)

// Config configures a Tavily provider.
type Config struct {
	APIKeys       []string
	BaseURL       string
	Client        *http.Client
	ReenableAfter time.Duration
	Keys          *keypool.Pool
	Breaker       *health.CircuitBreaker
	Logger        *slog.Logger
}

// Provider queries the Tavily search and extract APIs.
type Provider struct {
	baseURL string
	client  *http.Client
	keys    *keypool.Pool
	breaker *health.CircuitBreaker
	logger  *slog.Logger
}

// New builds a Tavily provider from cfg.
func New(cfg Config) *Provider {
	base := strings.TrimRight(cfg.BaseURL, "/")
	if base == "" {
		base = DefaultBaseURL
	}
	client := cfg.Client
	if client == nil {
		client = provider.NewHTTPClient()
	}
	pool := cfg.Keys
	if pool == nil {
		pool = keypool.NewWithReenable(cfg.APIKeys, cfg.ReenableAfter)
	}
	breaker := cfg.Breaker
	if breaker == nil {
		breaker = health.NewCircuitBreaker()
	}
	return &Provider{
		baseURL: base,
		client:  client,
		keys:    pool,
		breaker: breaker,
		logger:  cfg.Logger,
	}
}

// Name returns the provider name.
func (p *Provider) Name() string { return "tavily" }

// Capabilities returns the product capabilities Tavily supports.
func (p *Provider) Capabilities() provider.Capabilities {
	return provider.Capabilities{
		provider.CapSearch,
		provider.CapExtract,
		provider.CapMap,
		provider.CapAnswer,
		provider.CapNewsTopic,
	}
}

// AvailableKeys reports how many API keys are currently ready.
func (p *Provider) AvailableKeys() int { return p.keys.Available() }

// CircuitState returns the provider's circuit breaker state.
func (p *Provider) CircuitState() string { return p.breaker.State() }

type searchRequest struct {
	Query                string   `json:"query"`
	MaxResults           int      `json:"max_results"`
	SearchDepth          string   `json:"search_depth"`
	Topic                string   `json:"topic"`
	IncludeAnswer        bool     `json:"include_answer"`
	IncludeRawContent    bool     `json:"include_raw_content"`
	IncludePublishedDate bool     `json:"include_published_date"`
	IncludeDomains       []string `json:"include_domains,omitempty"`
	ExcludeDomains       []string `json:"exclude_domains,omitempty"`
	Country              string   `json:"country,omitempty"`
	ExactMatch           bool     `json:"exact_match,omitempty"`
	TimeRange            string   `json:"time_range,omitempty"`
	StartDate            string   `json:"start_date,omitempty"`
	EndDate              string   `json:"end_date,omitempty"`
	MaxAgeHours          *int     `json:"max_age_hours,omitempty"`
}

type searchResponse struct {
	Results []searchItem `json:"results"`
	Answer  string       `json:"answer"`
}

type searchItem struct {
	Title         string  `json:"title"`
	URL           string  `json:"url"`
	Content       string  `json:"content"`
	RawContent    string  `json:"raw_content"`
	Score         float64 `json:"score"`
	PublishedDate string  `json:"published_date"`
}

// tavilyCountriesByCode maps ISO 3166-1 alpha-2 codes to the exact lowercase
// country names accepted by Tavily's search API. Tavily supports 166 names
// (notably excluding Hong Kong) and expects "czech republic" rather than
// "czechia".
var tavilyCountriesByCode = map[string]string{
	"AD": "andorra", "AE": "united arab emirates", "AF": "afghanistan", "AL": "albania",
	"AM": "armenia", "AO": "angola", "AR": "argentina", "AT": "austria",
	"AU": "australia", "AZ": "azerbaijan", "BA": "bosnia and herzegovina", "BB": "barbados",
	"BD": "bangladesh", "BE": "belgium", "BF": "burkina faso", "BG": "bulgaria",
	"BH": "bahrain", "BI": "burundi", "BJ": "benin", "BN": "brunei",
	"BO": "bolivia", "BR": "brazil", "BS": "bahamas", "BT": "bhutan",
	"BW": "botswana", "BY": "belarus", "BZ": "belize", "CA": "canada",
	"CF": "central african republic", "CG": "congo", "CH": "switzerland", "CL": "chile",
	"CM": "cameroon", "CN": "china", "CO": "colombia", "CR": "costa rica",
	"CU": "cuba", "CV": "cape verde", "CY": "cyprus", "CZ": "czech republic",
	"DE": "germany", "DJ": "djibouti", "DK": "denmark", "DO": "dominican republic",
	"DZ": "algeria", "EC": "ecuador", "EE": "estonia", "EG": "egypt",
	"ER": "eritrea", "ES": "spain", "ET": "ethiopia", "FI": "finland",
	"FJ": "fiji", "FR": "france", "GA": "gabon", "GB": "united kingdom",
	"GE": "georgia", "GH": "ghana", "GM": "gambia", "GN": "guinea",
	"GQ": "equatorial guinea", "GR": "greece", "GT": "guatemala", "HN": "honduras",
	"HR": "croatia", "HT": "haiti", "HU": "hungary", "ID": "indonesia",
	"IE": "ireland", "IL": "israel", "IN": "india", "IQ": "iraq",
	"IR": "iran", "IS": "iceland", "IT": "italy", "JM": "jamaica",
	"JO": "jordan", "JP": "japan", "KE": "kenya", "KG": "kyrgyzstan",
	"KH": "cambodia", "KM": "comoros", "KP": "north korea", "KR": "south korea",
	"KW": "kuwait", "KZ": "kazakhstan", "LB": "lebanon", "LI": "liechtenstein",
	"LK": "sri lanka", "LR": "liberia", "LS": "lesotho", "LT": "lithuania",
	"LU": "luxembourg", "LV": "latvia", "LY": "libya", "MA": "morocco",
	"MC": "monaco", "MD": "moldova", "ME": "montenegro", "MG": "madagascar",
	"MK": "north macedonia", "ML": "mali", "MM": "myanmar", "MN": "mongolia",
	"MR": "mauritania", "MT": "malta", "MU": "mauritius", "MV": "maldives",
	"MW": "malawi", "MX": "mexico", "MY": "malaysia", "MZ": "mozambique",
	"NA": "namibia", "NE": "niger", "NG": "nigeria", "NI": "nicaragua",
	"NL": "netherlands", "NO": "norway", "NP": "nepal", "NZ": "new zealand",
	"OM": "oman", "PA": "panama", "PE": "peru", "PG": "papua new guinea",
	"PH": "philippines", "PK": "pakistan", "PL": "poland", "PT": "portugal",
	"PY": "paraguay", "QA": "qatar", "RO": "romania", "RS": "serbia",
	"RU": "russia", "RW": "rwanda", "SA": "saudi arabia", "SD": "sudan",
	"SE": "sweden", "SG": "singapore", "SI": "slovenia", "SK": "slovakia",
	"SN": "senegal", "SO": "somalia", "SS": "south sudan", "SV": "el salvador",
	"SY": "syria", "TD": "chad", "TG": "togo", "TH": "thailand",
	"TJ": "tajikistan", "TM": "turkmenistan", "TN": "tunisia", "TR": "turkey",
	"TT": "trinidad and tobago", "TW": "taiwan", "TZ": "tanzania", "UA": "ukraine",
	"UG": "uganda", "US": "united states", "UY": "uruguay", "UZ": "uzbekistan",
	"VE": "venezuela", "VN": "vietnam", "YE": "yemen", "ZA": "south africa",
	"ZM": "zambia", "ZW": "zimbabwe",
}

// tavilyCountryLookup maps normalized codes and accepted names to Tavily's
// lowercase country name. "UK" and "czechia" are preserved aliases for
// callers that use the shared Trellis country names; unknown values and
// unsupported names such as "hong kong" are absent and therefore dropped.
var tavilyCountryLookup = func() map[string]string {
	lookup := make(map[string]string, len(tavilyCountriesByCode)*2+2)
	for code, name := range tavilyCountriesByCode {
		lookup[strings.ToLower(code)] = name
		lookup[name] = name
	}
	lookup["uk"] = "united kingdom"
	lookup["czechia"] = "czech republic"
	return lookup
}()

// tavilyCountry maps a country code or name to a Tavily-supported lowercase
// country name. Unknown names and unsupported countries (including Hong Kong)
// are dropped so they never trigger a 400 response.
func tavilyCountry(raw string) string {
	key := strings.ToLower(strings.Join(strings.Fields(raw), " "))
	if key == "" {
		return ""
	}
	return tavilyCountryLookup[key]
}

// normalizeTimeRange maps Tavily's supported relative time ranges and their
// documented d/w/m/y aliases to canonical lowercase form, dropping unknown
// values.
func normalizeTimeRange(raw string) string {
	switch value := strings.ToLower(strings.TrimSpace(raw)); value {
	case "day", "d":
		return "day"
	case "week", "w":
		return "week"
	case "month", "m":
		return "month"
	case "year", "y":
		return "year"
	default:
		return ""
	}
}

// normalizeDomain lowercases and trims a hostname, stripping any scheme, path,
// wildcard prefix, or trailing dot.
func normalizeDomain(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return ""
		}
		s = u.Hostname()
	} else {
		s = strings.TrimPrefix(s, "*.")
		u, err := url.Parse("//" + s)
		if err != nil || u.Hostname() == "" {
			return ""
		}
		s = u.Hostname()
	}
	s = strings.TrimPrefix(s, "*.")
	s = strings.TrimSuffix(s, ".")
	if s == "" || strings.ContainsAny(s, " \t\r\n") {
		return ""
	}
	return s
}

func uniqueDomains(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, raw := range values {
		domain := normalizeDomain(raw)
		if domain == "" {
			continue
		}
		if _, ok := seen[domain]; ok {
			continue
		}
		seen[domain] = struct{}{}
		out = append(out, domain)
	}
	return out
}

// prepareDomains normalizes and dedupes include/exclude domains, removes
// overlaps (exclude wins), and clamps to Tavily's validation limits.
func prepareDomains(include, exclude []string) ([]string, []string) {
	inc := uniqueDomains(include)
	exc := uniqueDomains(exclude)
	if len(inc) > 0 && len(exc) > 0 {
		excluded := make(map[string]struct{}, len(exc))
		for _, domain := range exc {
			excluded[domain] = struct{}{}
		}
		filtered := inc[:0]
		for _, domain := range inc {
			if _, skip := excluded[domain]; !skip {
				filtered = append(filtered, domain)
			}
		}
		inc = filtered
	}
	if len(inc) > maxIncludeDomains {
		inc = inc[:maxIncludeDomains]
	}
	if len(exc) > maxExcludeDomains {
		exc = exc[:maxExcludeDomains]
	}
	return inc, exc
}

var publishedDateLayouts = []string{
	time.RFC1123Z,
	time.RFC1123,
	time.RFC822Z,
	time.RFC822,
	"Mon, 2 Jan 2006 15:04:05 -0700",
	"Mon, 2 Jan 2006 15:04:05 MST",
	"2 Jan 2006 15:04:05 -0700",
	"2 Jan 2006 15:04:05 MST",
	"02 Jan 2006 15:04:05 -0700",
	"02 Jan 2006 15:04:05 MST",
}

// normalizePublishedDate converts parseable RFC1123-style dates to YYYY-MM-DD
// and preserves unknown values verbatim.
func normalizePublishedDate(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	for _, layout := range publishedDateLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.Format("2006-01-02")
		}
	}
	return s
}

func isTavilyCapacityError(err error) bool {
	var httpErr *provider.HTTPError
	return errors.As(err, &httpErr) && httpErr.Status == statusTavilyFull
}

// doSearch sends one Tavily search request. When defer434 is true a 434
// capacity response is returned without cooling keys or starting a team
// cooldown, allowing the caller to retry once without max_age_hours.
func (p *Provider) doSearch(ctx context.Context, payload searchRequest, defer434 bool) (searchResponse, error) {
	var resp searchResponse
	opts := provider.DoOptions{
		Logger:            p.logger,
		MaxAttempts:       searchMaxAttempts,
		Breaker:           p.breaker,
		ForbiddenTerminal: true,
		KeyQuota:          tavilyKeyQuota,
		DefaultCooldown:   2 * time.Second,
	}
	if defer434 {
		opts.RateLimitTerminal = func(status int, _ []byte) bool {
			return status == statusTavilyFull
		}
	}
	err := provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, opts, func(ctx context.Context, key string) (*http.Request, error) {
		body, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/search", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		return req, nil
	}, &resp)
	return resp, err
}

// Search performs a Tavily web search.
func (p *Provider) Search(ctx context.Context, q provider.SearchQuery) (provider.SearchOutput, error) {
	maxResults := q.MaxResults
	if maxResults <= 0 {
		maxResults = defaultMaxResults
	} else if maxResults > maxSearchResults {
		maxResults = maxSearchResults
	}
	searchDepth := strings.ToLower(strings.TrimSpace(q.SearchDepth))
	switch searchDepth {
	case "basic", "advanced", "fast", "ultra-fast":
	default:
		searchDepth = "basic"
	}
	topic := strings.ToLower(strings.TrimSpace(q.TavilyTopic))
	switch topic {
	case "general", "news", "finance":
	default:
		topic = "general"
	}
	country := ""
	if topic == "general" {
		country = tavilyCountry(q.Country)
	}
	includeDomains, excludeDomains := prepareDomains(q.IncludeDomains, q.ExcludeDomains)
	var maxAgeHours *int
	if q.ForceFresh {
		zero := 0
		maxAgeHours = &zero
	}
	payload := searchRequest{
		Query:                q.Query,
		MaxResults:           maxResults,
		SearchDepth:          searchDepth,
		Topic:                topic,
		IncludeAnswer:        q.IncludeAnswer,
		IncludeRawContent:    q.IncludeContent,
		IncludePublishedDate: true,
		IncludeDomains:       includeDomains,
		ExcludeDomains:       excludeDomains,
		Country:              country,
		ExactMatch:           q.ExactMatch,
		TimeRange:            normalizeTimeRange(q.TimeRange),
		StartDate:            provider.ValidDate(q.FromDate),
		EndDate:              provider.ValidDate(q.ToDate),
		MaxAgeHours:          maxAgeHours,
	}
	resp, err := p.doSearch(ctx, payload, q.ForceFresh)
	if err != nil && q.ForceFresh && isTavilyCapacityError(err) {
		// A 434 means live-content capacity is exhausted. Tavily serves the
		// request from cache when max_age_hours is omitted, so retry once.
		payload.MaxAgeHours = nil
		resp, err = p.doSearch(ctx, payload, false)
	}
	if err != nil {
		return provider.SearchOutput{}, err
	}
	results := make([]provider.SearchResult, 0, len(resp.Results))
	citations := make([]provider.Citation, 0, len(resp.Results))
	for _, item := range resp.Results {
		content := ""
		if q.IncludeContent {
			content = item.RawContent
		}
		results = append(results, provider.SearchResult{
			Title:     item.Title,
			URL:       item.URL,
			Snippet:   item.Content,
			Content:   content,
			Published: normalizePublishedDate(item.PublishedDate),
			Score:     item.Score,
			Provider:  p.Name(),
			Source:    "web",
		})
		if item.URL != "" {
			citations = append(citations, provider.Citation{
				Title: item.Title,
				URL:   item.URL,
			})
		}
	}
	return provider.SearchOutput{
		Results:   results,
		Answer:    resp.Answer,
		Citations: citations,
	}, nil
}

type extractRequest struct {
	URLs            []string `json:"urls"`
	Format          string   `json:"format"`
	ExtractDepth    string   `json:"extract_depth"`
	Query           string   `json:"query,omitempty"`
	ChunksPerSource int      `json:"chunks_per_source,omitzero"`
}

type extractResponse struct {
	Results       []extractItem `json:"results"`
	FailedResults []failedItem  `json:"failed_results"`
}

type extractItem struct {
	URL        string `json:"url"`
	RawContent string `json:"raw_content"`
}

type failedItem struct {
	URL   string `json:"url"`
	Error string `json:"error"`
}

func formatFrom(formats []string) string {
	if len(formats) > 0 {
		switch strings.ToLower(strings.TrimSpace(formats[0])) {
		case "markdown", "md":
			return "markdown"
		case "text":
			return "text"
		}
	}
	return "markdown"
}

// Extract fetches readable content for one URL from Tavily.
func (p *Provider) Extract(ctx context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
	maxChars := q.MaxChars
	if maxChars <= 0 {
		maxChars = defaultMaxChars
	}
	depth := strings.ToLower(strings.TrimSpace(q.Depth))
	if depth != "advanced" {
		depth = "basic"
	}
	payload := extractRequest{
		URLs:         []string{q.URL},
		Format:       formatFrom(q.Formats),
		ExtractDepth: depth,
	}
	if query := strings.TrimSpace(q.Query); query != "" {
		payload.Query = query
		if q.ChunksPerSource > 0 {
			payload.ChunksPerSource = min(q.ChunksPerSource, 5)
		}
	}
	var resp extractResponse
	var usedKey string
	err := provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		Logger:            p.logger,
		MaxAttempts:       extractMaxAttempts,
		StopOnTimeout:     true,
		Breaker:           p.breaker,
		ForbiddenTerminal: true,
		KeyQuota:          tavilyKeyQuota,
		DefaultCooldown:   2 * time.Second,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		usedKey = key
		body, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/extract", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		return req, nil
	}, &resp)
	if err != nil {
		return provider.ExtractResult{}, err
	}
	detail := failedDetail(resp.FailedResults, usedKey)
	if len(resp.Results) == 0 {
		if detail == "" {
			detail = "no results"
		} else {
			detail = "no usable content: " + detail
		}
		return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: detail}
	}
	first := resp.Results[0]
	content := first.RawContent
	if strings.TrimSpace(content) == "" {
		if detail == "" {
			detail = "empty content"
		} else {
			detail = "no usable content: " + detail
		}
		return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: detail}
	}
	title := ""
	if firstLine, _, _ := strings.Cut(content, "\n"); strings.HasPrefix(strings.TrimSpace(firstLine), "# ") {
		title = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(firstLine), "# "))
	}
	truncatedContent, truncated := provider.Truncate(content, maxChars)
	resultURL := first.URL
	if resultURL == "" {
		resultURL = q.URL
	}
	return provider.ExtractResult{
		URL:       resultURL,
		Title:     title,
		Content:   truncatedContent,
		Truncated: truncated,
		Provider:  p.Name(),
	}, nil
}

type mapRequest struct {
	URL           string `json:"url"`
	Instructions  string `json:"instructions,omitempty"`
	MaxDepth      int    `json:"max_depth"`
	MaxBreadth    int    `json:"max_breadth"`
	Limit         int    `json:"limit"`
	AllowExternal bool   `json:"allow_external"`
}

type mapResponse struct {
	Results []jsontext.Value `json:"results"`
	BaseURL string           `json:"base_url"`
}

type mapEnvelope struct {
	URL         string `json:"url"`
	Title       string `json:"title"`
	Description string `json:"description"`
}

func decodeMapItem(raw jsontext.Value) (provider.MapResult, bool) {
	switch raw.Kind() {
	case jsontext.KindString:
		var url string
		if err := json.Unmarshal(raw, &url); err != nil {
			return provider.MapResult{}, false
		}
		url = strings.TrimSpace(url)
		if url == "" {
			return provider.MapResult{}, false
		}
		return provider.MapResult{URL: url}, true
	case jsontext.KindBeginObject:
		var item mapEnvelope
		if err := json.Unmarshal(raw, &item); err != nil {
			return provider.MapResult{}, false
		}
		url := strings.TrimSpace(item.URL)
		if url == "" {
			return provider.MapResult{}, false
		}
		return provider.MapResult{URL: url, Title: item.Title, Description: item.Description}, true
	default:
		return provider.MapResult{}, false
	}
}

// Map discovers URLs for a site with Tavily.
func (p *Provider) Map(ctx context.Context, q provider.MapQuery) ([]provider.MapResult, error) {
	limit := q.MaxResults
	if limit <= 0 {
		limit = defaultMapResults
	}
	breadth := min(max(limit, 20), 500)
	// Tavily's allow_external controls whether links to external domains are
	// returned and defaults to true upstream. It does not enable subdomain
	// mapping, and Registry MapCaps does not advertise subdomain support for
	// Tavily (include_subdomains is ignored), so send false explicitly to keep
	// results scoped to the target site.
	payload := mapRequest{
		URL:           q.URL,
		Instructions:  strings.TrimSpace(q.Query),
		MaxDepth:      1,
		MaxBreadth:    breadth,
		Limit:         limit,
		AllowExternal: false,
	}
	var resp mapResponse
	err := provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		Logger:            p.logger,
		MaxAttempts:       extractMaxAttempts,
		StopOnTimeout:     true,
		Breaker:           p.breaker,
		ForbiddenTerminal: true,
		KeyQuota:          tavilyKeyQuota,
		DefaultCooldown:   2 * time.Second,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		body, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/map", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		return req, nil
	}, &resp)
	if err != nil {
		return nil, err
	}
	results := make([]provider.MapResult, 0, min(len(resp.Results), limit))
	for _, raw := range resp.Results {
		if len(results) >= limit {
			break
		}
		if item, ok := decodeMapItem(raw); ok {
			results = append(results, item)
		}
	}
	return results, nil
}

func failedDetail(failed []failedItem, key string) string {
	for _, item := range failed {
		detail := provider.RedactKey(item.Error, key)
		if detail == "" {
			continue
		}
		return detail
	}
	return ""
}
