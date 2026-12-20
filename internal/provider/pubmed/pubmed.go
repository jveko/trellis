// Package pubmed implements literature search against the public PubMed
// E-utilities API (esearch + efetch).
package pubmed

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/keypool"
	"github.com/jveko/trellis/internal/provider"
)

const (
	// DefaultBaseURL is the production PubMed E-utilities endpoint.
	DefaultBaseURL = "https://eutils.ncbi.nlm.nih.gov/entrez/eutils"

	defaultMaxResults = 10
	maxResultsLimit   = 20
	searchMaxAttempts = 3
	maxResponseBytes  = 8 << 20
	maxErrorBodyLen   = 240
	maxRetryAfter     = 10 * time.Minute
	defaultCooldown   = 60 * time.Second
)

// Config configures a PubMed provider.
type Config struct {
	APIKeys       []string
	BaseURL       string
	Client        *http.Client
	ReenableAfter time.Duration
	Keys          *keypool.Pool
	Breaker       *health.CircuitBreaker
	Tool          string
	Email         string
}

// Provider queries PubMed through the NCBI E-utilities API.
type Provider struct {
	baseURL string
	client  *http.Client
	keys    *keypool.Pool
	breaker *health.CircuitBreaker
	tool    string
	email   string
}

// New builds a PubMed provider from cfg.
func New(cfg Config) *Provider {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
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
	tool := strings.TrimSpace(cfg.Tool)
	if tool == "" {
		tool = "trellis"
	}
	return &Provider{
		baseURL: base,
		client:  client,
		keys:    pool,
		breaker: breaker,
		tool:    tool,
		email:   strings.TrimSpace(cfg.Email),
	}
}

// Name returns the provider name.
func (p *Provider) Name() string { return "pubmed" }

// Capabilities returns the product capabilities PubMed supports.
func (p *Provider) Capabilities() provider.Capabilities {
	return provider.Capabilities{provider.CapSearch}
}

// AvailableKeys reports how many API keys are currently ready. A keyless
// provider reports zero.
func (p *Provider) AvailableKeys() int { return p.keys.Available() }

// CircuitState returns the provider's circuit breaker state.
func (p *Provider) CircuitState() string { return p.breaker.State() }

type esearchResponse struct {
	ESearchResult struct {
		IDList []string `json:"idlist"`
		Error  string   `json:"ERROR"`
	} `json:"esearchresult"`
}

// Search performs a PubMed search: esearch finds PMIDs, efetch fetches the
// matching abstracts.
func (p *Provider) Search(ctx context.Context, q provider.SearchQuery) (provider.SearchOutput, error) {
	resp, err := p.esearch(ctx, q)
	if err != nil {
		return provider.SearchOutput{}, err
	}
	if msg := strings.TrimSpace(resp.ESearchResult.Error); msg != "" {
		return provider.SearchOutput{}, &provider.HTTPError{
			Provider:  p.Name(),
			Status:    0,
			Body:      msg,
			Retryable: false,
		}
	}
	ids := make([]string, 0, len(resp.ESearchResult.IDList))
	for _, id := range resp.ESearchResult.IDList {
		if id = strings.TrimSpace(id); id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return provider.SearchOutput{}, nil
	}
	body, err := p.efetch(ctx, ids)
	if err != nil {
		return provider.SearchOutput{}, err
	}
	if bytes.Contains(body, []byte("ERROR")) {
		if msg := xmlErrorMessage(body); msg != "" {
			return provider.SearchOutput{}, &provider.HTTPError{
				Provider:  p.Name(),
				Status:    0,
				Body:      truncate(compact(msg), maxErrorBodyLen),
				Retryable: false,
			}
		}
	}
	var set pubmedArticleSet
	if err := xml.Unmarshal(body, &set); err != nil {
		return provider.SearchOutput{}, fmt.Errorf("pubmed: decode response: %w", err)
	}
	return mapArticles(set), nil
}

func (p *Provider) baseValues() url.Values {
	values := url.Values{}
	values.Set("tool", p.tool)
	if p.email != "" {
		values.Set("email", p.email)
	}
	return values
}

func (p *Provider) esearchValues(q provider.SearchQuery) url.Values {
	values := p.baseValues()
	values.Set("db", "pubmed")
	values.Set("term", q.Query)
	retmax := q.MaxResults
	if retmax <= 0 {
		retmax = defaultMaxResults
	}
	if retmax > maxResultsLimit {
		retmax = maxResultsLimit
	}
	values.Set("retmax", strconv.Itoa(retmax))
	values.Set("retmode", "json")
	values.Set("sort", "relevance")
	from := pubmedDate(q.FromDate)
	to := pubmedDate(q.ToDate)
	if from != "" || to != "" {
		values.Set("datetype", "pdat")
		if from != "" {
			values.Set("mindate", from)
		}
		if to != "" {
			values.Set("maxdate", to)
		}
	}
	return values
}

func pubmedDate(raw string) string {
	valid := provider.ValidDate(raw)
	if valid == "" {
		return ""
	}
	return strings.ReplaceAll(valid, "-", "/")
}

func (p *Provider) esearch(ctx context.Context, q provider.SearchQuery) (esearchResponse, error) {
	values := p.esearchValues(q)
	endpoint := p.baseURL + "/esearch.fcgi"
	if p.keys.Len() == 0 {
		body, err := p.directGet(ctx, endpoint, values, false)
		if err != nil {
			return esearchResponse{}, err
		}
		var out esearchResponse
		if err := json.Unmarshal(body, &out); err != nil {
			return esearchResponse{}, fmt.Errorf("pubmed: decode response: %w", err)
		}
		return out, nil
	}
	var out esearchResponse
	err := provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		MaxAttempts:   searchMaxAttempts,
		StopOnTimeout: true,
		Breaker:       p.breaker,
		AuthFailure:   pubmedAuthFailure,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		return newGetRequest(ctx, withAPIKey(endpoint, values, key), "application/json")
	}, &out)
	if err != nil {
		var httpErr *provider.HTTPError
		if errors.As(err, &httpErr) && httpErr != nil {
			if msg := jsonErrorMessage([]byte(httpErr.Body)); msg != "" {
				httpErr.Body = truncate(compact(msg), maxErrorBodyLen)
			}
		}
		return esearchResponse{}, err
	}
	return out, nil
}

func (p *Provider) efetch(ctx context.Context, ids []string) ([]byte, error) {
	values := p.baseValues()
	values.Set("db", "pubmed")
	values.Set("id", strings.Join(ids, ","))
	values.Set("retmode", "xml")
	values.Set("rettype", "abstract")
	endpoint := p.baseURL + "/efetch.fcgi"
	if p.keys.Len() == 0 {
		return p.directGet(ctx, endpoint, values, true)
	}
	return p.keyedGet(ctx, endpoint, values, true)
}

func withAPIKey(endpoint string, values url.Values, key string) string {
	encoded := values.Encode()
	if key == "" {
		if encoded == "" {
			return endpoint
		}
		return endpoint + "?" + encoded
	}
	if encoded != "" {
		return endpoint + "?" + encoded + "&api_key=" + url.QueryEscape(key)
	}
	return endpoint + "?api_key=" + url.QueryEscape(key)
}

func acceptFor(xmlBody bool) string {
	if xmlBody {
		return "application/xml"
	}
	return "application/json"
}

func newGetRequest(ctx context.Context, endpoint, accept string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	return req, nil
}

func circuitOpenError(name string, retryAfter time.Duration) *provider.HTTPError {
	return &provider.HTTPError{
		Provider:   name,
		Status:     http.StatusServiceUnavailable,
		Body:       fmt.Sprintf("circuit open; retry after %ds", int(retryAfter.Seconds()+0.999)),
		Retryable:  true,
		RetryAfter: retryAfter,
	}
}

func (p *Provider) directGet(ctx context.Context, endpoint string, values url.Values, xmlBody bool) ([]byte, error) {
	release, slotErr := provider.AcquireSlot(ctx, p.Name())
	if slotErr != nil {
		return nil, fmt.Errorf("pubmed: %w", slotErr)
	}
	defer release()
	if ok, retryAfter := p.breaker.Allow(); !ok {
		return nil, circuitOpenError(p.Name(), retryAfter)
	}
	req, err := newGetRequest(ctx, withAPIKey(endpoint, values, ""), acceptFor(xmlBody))
	if err != nil {
		p.breaker.ReleaseProbe()
		return nil, fmt.Errorf("pubmed: build request: %w", err)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			p.breaker.ReleaseProbe()
			return nil, fmt.Errorf("pubmed: %w", ctxErr)
		}
		p.breaker.RecordOutcome(0, true)
		return nil, fmt.Errorf("pubmed: request failed: %w", err)
	}
	p.breaker.RecordOutcome(resp.StatusCode, false)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("pubmed: read response: %w", err)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return body, nil
	}
	return nil, p.httpError(resp.StatusCode, resp.Header, body, xmlBody)
}

func (p *Provider) httpError(status int, header http.Header, body []byte, xmlBody bool) *provider.HTTPError {
	httpErr := &provider.HTTPError{
		Provider: p.Name(),
		Status:   status,
		Body:     truncate(errorMessage(body, xmlBody), maxErrorBodyLen),
	}
	switch {
	case status == http.StatusTooManyRequests:
		httpErr.Retryable = true
		httpErr.RetryAfter = parseRetryAfter(header.Get("Retry-After"))
	case status == http.StatusRequestTimeout || status >= 500:
		httpErr.Retryable = true
	}
	return httpErr
}

func (p *Provider) keyedGet(ctx context.Context, endpoint string, values url.Values, xmlBody bool) ([]byte, error) {
	attempts := searchMaxAttempts
	if attempts > p.keys.Len() {
		attempts = p.keys.Len()
	}
	var lastErr error
	for range attempts {
		if ok, retryAfter := p.breaker.Allow(); !ok {
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, circuitOpenError(p.Name(), retryAfter)
		}
		idx, key, ok := p.keys.Acquire()
		if !ok {
			p.breaker.ReleaseProbe()
			if lastErr == nil {
				lastErr = &provider.HTTPError{
					Provider:   p.Name(),
					Status:     http.StatusTooManyRequests,
					Body:       "all API keys are cooling down",
					Retryable:  true,
					RetryAfter: p.keys.RetryAfter(),
				}
			}
			break
		}
		req, err := newGetRequest(ctx, withAPIKey(endpoint, values, key), acceptFor(xmlBody))
		if err != nil {
			p.breaker.ReleaseProbe()
			return nil, fmt.Errorf("pubmed: build request: %w", err)
		}
		resp, err := p.client.Do(req)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				p.breaker.ReleaseProbe()
				return nil, fmt.Errorf("pubmed: %w", ctxErr)
			}
			p.breaker.RecordOutcome(0, true)
			p.keys.Fail(idx)
			lastErr = fmt.Errorf("pubmed: request failed: %w", err)
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
		_ = resp.Body.Close()
		if readErr != nil {
			p.breaker.RecordOutcome(0, true)
			p.keys.Fail(idx)
			lastErr = fmt.Errorf("pubmed: read response: %w", readErr)
			continue
		}
		p.breaker.RecordOutcome(resp.StatusCode, false)
		status := resp.StatusCode
		msg := errorMessage(body, xmlBody)
		if key != "" {
			msg = strings.ReplaceAll(msg, key, "[redacted]")
		}
		msg = truncate(compact(msg), maxErrorBodyLen)
		switch {
		case status >= 200 && status < 300:
			p.keys.Success(idx)
			return body, nil
		case pubmedAuthFailure(status, body):
			p.keys.Fail(idx)
			lastErr = &provider.HTTPError{
				Provider:  p.Name(),
				Status:    status,
				Body:      msg,
				Retryable: true,
			}
		case status == http.StatusTooManyRequests:
			cooldown := parseRetryAfter(resp.Header.Get("Retry-After"))
			if cooldown <= 0 {
				cooldown = defaultCooldown
			}
			p.keys.Exhaust(idx, cooldown)
			lastErr = &provider.HTTPError{
				Provider:   p.Name(),
				Status:     status,
				Body:       msg,
				Retryable:  true,
				RetryAfter: cooldown,
			}
		case status == http.StatusPaymentRequired:
			p.keys.Exhaust(idx, defaultCooldown)
			lastErr = &provider.HTTPError{
				Provider:   p.Name(),
				Status:     status,
				Body:       msg,
				Retryable:  true,
				RetryAfter: defaultCooldown,
			}
		case status == http.StatusRequestTimeout:
			p.keys.Fail(idx)
			return nil, &provider.HTTPError{
				Provider:  p.Name(),
				Status:    status,
				Body:      msg,
				Retryable: false,
			}
		case status == http.StatusUnauthorized || status == http.StatusForbidden:
			p.keys.Fail(idx)
			lastErr = &provider.HTTPError{
				Provider:  p.Name(),
				Status:    status,
				Body:      msg,
				Retryable: true,
			}
		case status >= 500:
			p.keys.Fail(idx)
			lastErr = &provider.HTTPError{
				Provider:  p.Name(),
				Status:    status,
				Body:      msg,
				Retryable: true,
			}
		default:
			return nil, &provider.HTTPError{
				Provider:  p.Name(),
				Status:    status,
				Body:      msg,
				Retryable: false,
			}
		}
	}
	if lastErr == nil {
		return nil, fmt.Errorf("pubmed: no attempt succeeded")
	}
	return nil, lastErr
}

func pubmedAuthFailure(status int, body []byte) bool {
	if status != http.StatusBadRequest {
		return false
	}
	lower := strings.ToLower(string(body))
	return (strings.Contains(lower, "api key") || strings.Contains(lower, "api_key") || strings.Contains(lower, "apikey")) &&
		strings.Contains(lower, "invalid")
}

func jsonErrorMessage(raw []byte) string {
	trimmed := strings.TrimSpace(string(raw))
	if !strings.HasPrefix(trimmed, "{") {
		return ""
	}
	var parsed struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return ""
	}
	return strings.TrimSpace(parsed.Error)
}

func errorMessage(body []byte, xmlBody bool) string {
	if msg := jsonErrorMessage(body); msg != "" {
		return compact(msg)
	}
	if xmlBody {
		if msg := xmlErrorMessage(body); msg != "" {
			return compact(msg)
		}
	}
	return snippetText(body)
}

func xmlErrorMessage(body []byte) string {
	dec := xml.NewDecoder(bytes.NewReader(body))
	for {
		tok, err := dec.Token()
		if err != nil {
			return ""
		}
		start, ok := tok.(xml.StartElement)
		if !ok || !strings.EqualFold(start.Name.Local, "ERROR") {
			continue
		}
		var text xmlText
		if err := dec.DecodeElement(&text, &start); err != nil {
			return ""
		}
		if msg := strings.TrimSpace(text.Text); msg != "" {
			return msg
		}
	}
}

func parseRetryAfter(value string) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds <= 0 {
			return 0
		}
		return min(time.Duration(seconds)*time.Second, maxRetryAfter)
	}
	if t, err := http.ParseTime(value); err == nil {
		d := time.Until(t)
		if d <= 0 {
			return 0
		}
		return min(d, maxRetryAfter)
	}
	return 0
}

func compact(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func snippetText(body []byte) string {
	var b strings.Builder
	b.Grow(min(len(body), maxErrorBodyLen))
	prevSpace := false
	for _, r := range string(body) {
		if unicode.IsSpace(r) {
			if b.Len() > 0 {
				prevSpace = true
			}
			continue
		}
		if !unicode.IsPrint(r) {
			continue
		}
		if prevSpace {
			b.WriteByte(' ')
			prevSpace = false
		}
		b.WriteRune(r)
		if b.Len() >= maxErrorBodyLen {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

type xmlText struct {
	Text string
}

func (t *xmlText) UnmarshalXML(dec *xml.Decoder, start xml.StartElement) error {
	var b strings.Builder
	depth := 1
	for depth > 0 {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		switch v := tok.(type) {
		case xml.CharData:
			b.Write(v)
		case xml.StartElement:
			depth++
		case xml.EndElement:
			depth--
		}
	}
	t.Text = b.String()
	return nil
}

type abstractText struct {
	Label string
	Text  string
}

func (a *abstractText) UnmarshalXML(dec *xml.Decoder, start xml.StartElement) error {
	for _, attr := range start.Attr {
		if attr.Name.Local == "Label" {
			a.Label = attr.Value
		}
	}
	var b strings.Builder
	depth := 1
	for depth > 0 {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		switch v := tok.(type) {
		case xml.CharData:
			b.Write(v)
		case xml.StartElement:
			depth++
		case xml.EndElement:
			depth--
		}
	}
	a.Text = b.String()
	return nil
}

type pubmedArticleSet struct {
	Articles []pubmedArticle `xml:"PubmedArticle"`
}

type pubmedArticle struct {
	MedlineCitation medlineCitation `xml:"MedlineCitation"`
}

type medlineCitation struct {
	PMID    xmlText `xml:"PMID"`
	Article article `xml:"Article"`
}

type article struct {
	ArticleTitle xmlText       `xml:"ArticleTitle"`
	Abstract     abstract      `xml:"Abstract"`
	AuthorList   authorList    `xml:"AuthorList"`
	Journal      journal       `xml:"Journal"`
	ArticleDate  []articleDate `xml:"ArticleDate"`
}

type abstract struct {
	AbstractText []abstractText `xml:"AbstractText"`
}

type authorList struct {
	Authors []author `xml:"Author"`
}

type author struct {
	LastName       xmlText `xml:"LastName"`
	ForeName       xmlText `xml:"ForeName"`
	Initials       xmlText `xml:"Initials"`
	CollectiveName xmlText `xml:"CollectiveName"`
}

type journal struct {
	JournalIssue journalIssue `xml:"JournalIssue"`
}

type journalIssue struct {
	PubDate pubDate `xml:"PubDate"`
}

type pubDate struct {
	Year        xmlText `xml:"Year"`
	Month       xmlText `xml:"Month"`
	Day         xmlText `xml:"Day"`
	MedlineDate xmlText `xml:"MedlineDate"`
}

type articleDate struct {
	Year  xmlText `xml:"Year"`
	Month xmlText `xml:"Month"`
	Day   xmlText `xml:"Day"`
}

func mapArticles(set pubmedArticleSet) provider.SearchOutput {
	results := make([]provider.SearchResult, 0, len(set.Articles))
	citations := make([]provider.Citation, 0, len(set.Articles))
	for _, entry := range set.Articles {
		citation := entry.MedlineCitation
		art := citation.Article
		pmid := compact(citation.PMID.Text)
		target := ""
		if pmid != "" {
			target = "https://pubmed.ncbi.nlm.nih.gov/" + pmid + "/"
		}
		title := compact(art.ArticleTitle.Text)
		snippet := abstractSnippet(art.Abstract)
		authorName := joinAuthors(art.AuthorList.Authors)
		published := publishedDate(art)
		results = append(results, provider.SearchResult{
			Title:     title,
			URL:       target,
			Snippet:   snippet,
			Published: published,
			Author:    authorName,
			Provider:  "pubmed",
			Source:    "web",
		})
		if target != "" {
			citations = append(citations, provider.Citation{
				Title: title,
				URL:   target,
			})
		}
	}
	return provider.SearchOutput{
		Results:   results,
		Citations: citations,
	}
}

func abstractSnippet(abs abstract) string {
	parts := make([]string, 0, len(abs.AbstractText))
	for _, section := range abs.AbstractText {
		if text := compact(section.Text); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, " ")
}

func joinAuthors(authors []author) string {
	names := make([]string, 0, len(authors))
	for _, entry := range authors {
		last := compact(entry.LastName.Text)
		fore := compact(entry.ForeName.Text)
		if fore == "" {
			fore = compact(entry.Initials.Text)
		}
		name := ""
		switch {
		case last != "" && fore != "":
			name = last + " " + fore
		case last != "":
			name = last
		case fore != "":
			name = fore
		default:
			name = compact(entry.CollectiveName.Text)
		}
		if name != "" {
			names = append(names, name)
		}
	}
	return strings.Join(names, ", ")
}

func publishedDate(art article) string {
	for _, date := range art.ArticleDate {
		if value := joinDateParts(date.Year.Text, date.Month.Text, date.Day.Text); value != "" {
			return value
		}
	}
	pub := art.Journal.JournalIssue.PubDate
	if medline := compact(pub.MedlineDate.Text); medline != "" {
		return medline
	}
	return joinDateParts(pub.Year.Text, pub.Month.Text, pub.Day.Text)
}

func joinDateParts(year, month, day string) string {
	parts := make([]string, 0, 3)
	for _, raw := range []string{year, month, day} {
		if value := compact(raw); value != "" {
			parts = append(parts, value)
		}
	}
	return strings.Join(parts, " ")
}
