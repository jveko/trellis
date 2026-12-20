package pubmed_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/keypool"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/provider/pubmed"
)

const stubArticleSet = `<PubmedArticleSet>
  <PubmedArticle><MedlineCitation><PMID>111</PMID><Article><ArticleTitle>One</ArticleTitle></Article></MedlineCitation></PubmedArticle>
  <PubmedArticle><MedlineCitation><PMID>222</PMID><Article><ArticleTitle>Two</ArticleTitle></Article></MedlineCitation></PubmedArticle>
</PubmedArticleSet>`

const stubIDList = `{"esearchresult":{"idlist":["111","222"]}}`

func queryValues(pairs ...string) url.Values {
	values := url.Values{}
	for i := 0; i+1 < len(pairs); i += 2 {
		values.Set(pairs[i], pairs[i+1])
	}
	return values
}

type capturedRequest struct {
	method string
	path   string
	query  url.Values
}

func TestStatusCapabilitiesAndDefaults(t *testing.T) {
	t.Parallel()
	if got := pubmed.DefaultBaseURL; got != "https://eutils.ncbi.nlm.nih.gov/entrez/eutils" {
		t.Fatalf("DefaultBaseURL = %q", got)
	}
	keyless := pubmed.New(pubmed.Config{})
	if got := keyless.Name(); got != "pubmed" {
		t.Fatalf("Name() = %q, want pubmed", got)
	}
	caps := keyless.Capabilities()
	if len(caps) != 1 || !caps.Has(provider.CapSearch) {
		t.Fatalf("Capabilities() = %v, want only search", caps)
	}
	if got := keyless.AvailableKeys(); got != 0 {
		t.Fatalf("keyless AvailableKeys() = %d, want 0", got)
	}
	if got := keyless.CircuitState(); got != "closed" {
		t.Fatalf("CircuitState() = %q, want closed", got)
	}
	keyed := pubmed.New(pubmed.Config{APIKeys: []string{"a", "b", "c"}})
	if got := keyed.AvailableKeys(); got != 3 {
		t.Fatalf("keyed AvailableKeys() = %d, want 3", got)
	}
}

func TestSearchESearchParamsAndEfetchFlow(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		query      provider.SearchQuery
		tool       string
		email      string
		wantSearch url.Values
	}{
		{
			name:  "defaults",
			query: provider.SearchQuery{Query: "cancer immunotherapy"},
			wantSearch: queryValues(
				"db", "pubmed",
				"term", "cancer immunotherapy",
				"retmax", "10",
				"retmode", "json",
				"sort", "relevance",
				"tool", "trellis",
			),
		},
		{
			name:  "custom tool and email",
			query: provider.SearchQuery{Query: "q"},
			tool:  "my-tool",
			email: "ops@example.org",
			wantSearch: queryValues(
				"db", "pubmed",
				"term", "q",
				"retmax", "10",
				"retmode", "json",
				"sort", "relevance",
				"tool", "my-tool",
				"email", "ops@example.org",
			),
		},
		{
			name:  "max results capped at 20",
			query: provider.SearchQuery{Query: "q", MaxResults: 42},
			wantSearch: queryValues(
				"db", "pubmed",
				"term", "q",
				"retmax", "20",
				"retmode", "json",
				"sort", "relevance",
				"tool", "trellis",
			),
		},
		{
			name:  "non-positive max results uses default",
			query: provider.SearchQuery{Query: "q", MaxResults: -3},
			wantSearch: queryValues(
				"db", "pubmed",
				"term", "q",
				"retmax", "10",
				"retmode", "json",
				"sort", "relevance",
				"tool", "trellis",
			),
		},
		{
			name:  "max results one preserved",
			query: provider.SearchQuery{Query: "q", MaxResults: 1},
			wantSearch: queryValues(
				"db", "pubmed",
				"term", "q",
				"retmax", "1",
				"retmode", "json",
				"sort", "relevance",
				"tool", "trellis",
			),
		},
		{
			name: "full date range converted",
			query: provider.SearchQuery{
				Query:    "q",
				FromDate: "2024-01-15",
				ToDate:   "2024-12-31",
			},
			wantSearch: queryValues(
				"db", "pubmed",
				"term", "q",
				"retmax", "10",
				"retmode", "json",
				"sort", "relevance",
				"tool", "trellis",
				"datetype", "pdat",
				"mindate", "2024/01/15",
				"maxdate", "2024/12/31",
			),
		},
		{
			name:  "from date only",
			query: provider.SearchQuery{Query: "q", FromDate: "2024-02-01"},
			wantSearch: queryValues(
				"db", "pubmed",
				"term", "q",
				"retmax", "10",
				"retmode", "json",
				"sort", "relevance",
				"tool", "trellis",
				"datetype", "pdat",
				"mindate", "2024/02/01",
			),
		},
		{
			name: "invalid from date omitted while valid to date kept",
			query: provider.SearchQuery{
				Query:    "q",
				FromDate: "2024-13-40",
				ToDate:   "2024-06-30",
			},
			wantSearch: queryValues(
				"db", "pubmed",
				"term", "q",
				"retmax", "10",
				"retmode", "json",
				"sort", "relevance",
				"tool", "trellis",
				"datetype", "pdat",
				"maxdate", "2024/06/30",
			),
		},
		{
			name: "invalid dates omitted",
			query: provider.SearchQuery{
				Query:    "q",
				FromDate: "yesterday",
				ToDate:   "2024-13-40",
			},
			wantSearch: queryValues(
				"db", "pubmed",
				"term", "q",
				"retmax", "10",
				"retmode", "json",
				"sort", "relevance",
				"tool", "trellis",
			),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				mu       sync.Mutex
				requests []capturedRequest
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				requests = append(requests, capturedRequest{
					method: r.Method,
					path:   r.URL.Path,
					query:  r.URL.Query(),
				})
				mu.Unlock()
				switch r.URL.Path {
				case "/esearch.fcgi":
					_, _ = w.Write([]byte(stubIDList))
				case "/efetch.fcgi":
					_, _ = w.Write([]byte(stubArticleSet))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			p := pubmed.New(pubmed.Config{
				BaseURL: srv.URL,
				Client:  srv.Client(),
				Tool:    tc.tool,
				Email:   tc.email,
			})
			out, err := p.Search(context.Background(), tc.query)
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			if len(out.Results) != 2 {
				t.Fatalf("len(Results) = %d, want 2", len(out.Results))
			}

			wantTool := tc.tool
			if wantTool == "" {
				wantTool = "trellis"
			}
			wantEfetch := queryValues(
				"db", "pubmed",
				"id", "111,222",
				"retmode", "xml",
				"rettype", "abstract",
				"tool", wantTool,
			)
			if tc.email != "" {
				wantEfetch.Set("email", tc.email)
			}

			mu.Lock()
			got := append([]capturedRequest(nil), requests...)
			mu.Unlock()
			if len(got) != 2 {
				t.Fatalf("request count = %d, want 2 (esearch then efetch): %+v", len(got), got)
			}
			if got[0].method != http.MethodGet || got[0].path != "/esearch.fcgi" {
				t.Fatalf("first request = %s %s, want GET /esearch.fcgi", got[0].method, got[0].path)
			}
			if !reflect.DeepEqual(got[0].query, tc.wantSearch) {
				t.Fatalf("esearch query = %v, want %v", got[0].query, tc.wantSearch)
			}
			if got[1].method != http.MethodGet || got[1].path != "/efetch.fcgi" {
				t.Fatalf("second request = %s %s, want GET /efetch.fcgi", got[1].method, got[1].path)
			}
			if !reflect.DeepEqual(got[1].query, wantEfetch) {
				t.Fatalf("efetch query = %v, want %v", got[1].query, wantEfetch)
			}
		})
	}
}

func TestSearchMapsEfetchXML(t *testing.T) {
	t.Parallel()
	const articleSet = `<?xml version="1.0" encoding="UTF-8"?>
<PubmedArticleSet>
  <PubmedArticle>
    <MedlineCitation>
      <PMID>111</PMID>
      <Article>
        <ArticleTitle>  A   Study
          of   Agents  </ArticleTitle>
        <Abstract>
          <AbstractText Label="BACKGROUND">First  part
            of the abstract.</AbstractText>
          <AbstractText Label="METHODS">Second part.</AbstractText>
        </Abstract>
        <AuthorList>
          <Author><LastName>Lovelace</LastName><ForeName>Ada  B</ForeName></Author>
          <Author><LastName>Turing</LastName><Initials>A</Initials></Author>
          <Author><CollectiveName>The  Consortium</CollectiveName></Author>
        </AuthorList>
        <Journal>
          <JournalIssue>
            <PubDate><Year>2020</Year><Month>01</Month><Day>02</Day></PubDate>
          </JournalIssue>
          <Title>Journal Title</Title>
        </Journal>
        <ArticleDate DateType="Electronic"><Year>2024</Year><Month>03</Month><Day>15</Day></ArticleDate>
        <ELocationID EIdType="doi">10.1000/xyz</ELocationID>
      </Article>
    </MedlineCitation>
    <PubmedData>
      <ArticleIdList><ArticleId IdType="doi">10.1001/whatever</ArticleId></ArticleIdList>
    </PubmedData>
  </PubmedArticle>
  <PubmedArticle>
    <MedlineCitation>
      <PMID>222</PMID>
      <Article>
        <ArticleTitle>Medline date paper</ArticleTitle>
        <Abstract><AbstractText>Only section.</AbstractText></Abstract>
        <AuthorList><Author><LastName>Curie</LastName></Author></AuthorList>
        <Journal>
          <JournalIssue>
            <PubDate><MedlineDate> 2019  Winter </MedlineDate></PubDate>
          </JournalIssue>
        </Journal>
      </Article>
    </MedlineCitation>
  </PubmedArticle>
  <PubmedArticle>
    <MedlineCitation>
      <PMID>333</PMID>
      <Article>
        <ArticleTitle>Journal date paper</ArticleTitle>
        <Journal>
          <JournalIssue>
            <PubDate><Year>2021</Year><Month>07</Month><Day>04</Day></PubDate>
          </JournalIssue>
        </Journal>
      </Article>
    </MedlineCitation>
  </PubmedArticle>
</PubmedArticleSet>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/esearch.fcgi":
			_, _ = w.Write([]byte(`{"esearchresult":{"idlist":["111","222","333"]}}`))
		case "/efetch.fcgi":
			_, _ = w.Write([]byte(articleSet))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p := pubmed.New(pubmed.Config{BaseURL: srv.URL, Client: srv.Client()})
	out, err := p.Search(context.Background(), provider.SearchQuery{Query: "agents"})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	wantResults := []provider.SearchResult{
		{
			Title:     "A Study of Agents",
			URL:       "https://pubmed.ncbi.nlm.nih.gov/111/",
			Snippet:   "First part of the abstract. Second part.",
			Published: "2024 03 15",
			Author:    "Lovelace Ada B, Turing A, The Consortium",
			Provider:  "pubmed",
			Source:    "web",
		},
		{
			Title:     "Medline date paper",
			URL:       "https://pubmed.ncbi.nlm.nih.gov/222/",
			Snippet:   "Only section.",
			Published: "2019 Winter",
			Author:    "Curie",
			Provider:  "pubmed",
			Source:    "web",
		},
		{
			Title:     "Journal date paper",
			URL:       "https://pubmed.ncbi.nlm.nih.gov/333/",
			Snippet:   "",
			Published: "2021 07 04",
			Author:    "",
			Provider:  "pubmed",
			Source:    "web",
		},
	}
	if !reflect.DeepEqual(out.Results, wantResults) {
		t.Fatalf("Results = %+v\nwant %+v", out.Results, wantResults)
	}
	wantCitations := []provider.Citation{
		{Title: "A Study of Agents", URL: "https://pubmed.ncbi.nlm.nih.gov/111/"},
		{Title: "Medline date paper", URL: "https://pubmed.ncbi.nlm.nih.gov/222/"},
		{Title: "Journal date paper", URL: "https://pubmed.ncbi.nlm.nih.gov/333/"},
	}
	if !reflect.DeepEqual(out.Citations, wantCitations) {
		t.Fatalf("Citations = %+v, want %+v", out.Citations, wantCitations)
	}
}

func TestSearchEmptyIDListSkipsEfetch(t *testing.T) {
	t.Parallel()
	var (
		mu          sync.Mutex
		efetchCalls int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/efetch.fcgi" {
			mu.Lock()
			efetchCalls++
			mu.Unlock()
		}
		_, _ = w.Write([]byte(`{"esearchresult":{"idlist":[]}}`))
	}))
	defer srv.Close()

	p := pubmed.New(pubmed.Config{BaseURL: srv.URL, Client: srv.Client()})
	out, err := p.Search(context.Background(), provider.SearchQuery{Query: "nothing"})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if len(out.Results) != 0 || len(out.Citations) != 0 || out.Answer != "" {
		t.Fatalf("SearchOutput = %+v, want empty", out)
	}
	mu.Lock()
	defer mu.Unlock()
	if efetchCalls != 0 {
		t.Fatalf("efetch calls = %d, want 0", efetchCalls)
	}
}

func TestSearchESearchResultErrorOn200(t *testing.T) {
	t.Parallel()
	var (
		mu          sync.Mutex
		efetchCalls int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/efetch.fcgi" {
			mu.Lock()
			efetchCalls++
			mu.Unlock()
		}
		_, _ = w.Write([]byte(`{"esearchresult":{"idlist":["111"],"ERROR":" Invalid query "}}`))
	}))
	defer srv.Close()

	p := pubmed.New(pubmed.Config{BaseURL: srv.URL, Client: srv.Client()})
	_, err := p.Search(context.Background(), provider.SearchQuery{Query: "bad"})
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %T %v, want *provider.HTTPError", err, err)
	}
	if httpErr.Provider != "pubmed" || httpErr.Status != 0 || httpErr.Retryable {
		t.Fatalf("HTTPError = %+v, want provider pubmed status 0 non-retryable", httpErr)
	}
	if !strings.Contains(httpErr.Body, "Invalid query") {
		t.Fatalf("Body = %q, want to contain %q", httpErr.Body, "Invalid query")
	}
	mu.Lock()
	defer mu.Unlock()
	if efetchCalls != 0 {
		t.Fatalf("efetch calls = %d, want 0", efetchCalls)
	}
}

func TestSearchEfetchXMLErrorMakesNoKeyStrikes(t *testing.T) {
	t.Parallel()
	pool := keypool.New([]string{"key-a", "key-b"})
	var (
		mu          sync.Mutex
		efetchKeys  []string
		efetchCalls int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/esearch.fcgi":
			_, _ = w.Write([]byte(`{"esearchresult":{"idlist":["111"]}}`))
		case "/efetch.fcgi":
			mu.Lock()
			efetchCalls++
			efetchKeys = append(efetchKeys, r.URL.Query().Get("api_key"))
			mu.Unlock()
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`<eFetchResult><ERROR>Invalid id: 999</ERROR></eFetchResult>`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p := pubmed.New(pubmed.Config{
		BaseURL: srv.URL,
		Client:  srv.Client(),
		Keys:    pool,
	})
	_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %T %v, want *provider.HTTPError", err, err)
	}
	if httpErr.Provider != "pubmed" || httpErr.Status != http.StatusBadRequest || httpErr.Retryable {
		t.Fatalf("HTTPError = %+v, want provider pubmed status 400 non-retryable", httpErr)
	}
	if !strings.Contains(httpErr.Body, "Invalid id: 999") {
		t.Fatalf("Body = %q, want to contain %q", httpErr.Body, "Invalid id: 999")
	}
	if got := pool.Failures(0); got != 0 {
		t.Fatalf("pool.Failures(0) = %d, want 0", got)
	}
	if got := pool.Failures(1); got != 0 {
		t.Fatalf("pool.Failures(1) = %d, want 0", got)
	}
	if got := p.AvailableKeys(); got != 2 {
		t.Fatalf("AvailableKeys() = %d, want 2", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if efetchCalls != 1 {
		t.Fatalf("efetch calls = %d, want 1", efetchCalls)
	}
	if len(efetchKeys) != 1 || efetchKeys[0] == "" {
		t.Fatalf("efetch api_key = %v, want non-empty key", efetchKeys)
	}
}

func TestSearchKeyFailoverOnAuthFailure(t *testing.T) {
	t.Parallel()
	pool := keypool.New([]string{"key-a", "key-b"})
	var (
		mu       sync.Mutex
		seenKeys []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Query().Get("api_key")
		mu.Lock()
		seenKeys = append(seenKeys, key)
		mu.Unlock()
		if key == "key-a" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"API key invalid"}`))
			return
		}
		_, _ = w.Write([]byte(`{"esearchresult":{"idlist":[]}}`))
	}))
	defer srv.Close()

	p := pubmed.New(pubmed.Config{
		BaseURL: srv.URL,
		Client:  srv.Client(),
		Keys:    pool,
	})
	if _, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"}); err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	mu.Lock()
	gotKeys := append([]string(nil), seenKeys...)
	mu.Unlock()
	wantKeys := []string{"key-a", "key-b"}
	if !reflect.DeepEqual(gotKeys, wantKeys) {
		t.Fatalf("api keys seen = %v, want %v", gotKeys, wantKeys)
	}
	if got := pool.Failures(0); got != 1 {
		t.Fatalf("pool.Failures(0) = %d, want 1", got)
	}
	if got := pool.Failures(1); got != 0 {
		t.Fatalf("pool.Failures(1) = %d, want 0", got)
	}
	if got := p.AvailableKeys(); got != 1 {
		t.Fatalf("AvailableKeys() = %d, want 1", got)
	}
}

func TestSearchKeyFailoverOnRateLimit(t *testing.T) {
	t.Parallel()
	pool := keypool.New([]string{"key-a", "key-b"})
	var (
		mu       sync.Mutex
		seenKeys []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Query().Get("api_key")
		mu.Lock()
		seenKeys = append(seenKeys, key)
		mu.Unlock()
		if key == "key-a" {
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte("slow down"))
			return
		}
		_, _ = w.Write([]byte(`{"esearchresult":{"idlist":[]}}`))
	}))
	defer srv.Close()

	p := pubmed.New(pubmed.Config{
		BaseURL: srv.URL,
		Client:  srv.Client(),
		Keys:    pool,
	})
	if _, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"}); err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	mu.Lock()
	gotKeys := append([]string(nil), seenKeys...)
	mu.Unlock()
	wantKeys := []string{"key-a", "key-b"}
	if !reflect.DeepEqual(gotKeys, wantKeys) {
		t.Fatalf("api keys seen = %v, want %v", gotKeys, wantKeys)
	}
	if got := pool.Failures(0); got != 0 {
		t.Fatalf("pool.Failures(0) = %d, want 0 (429 cools without striking)", got)
	}
	if got := p.AvailableKeys(); got != 1 {
		t.Fatalf("AvailableKeys() = %d, want 1 (rate-limited key cooled)", got)
	}
}

func TestSearchKeyFailoverOnServerError(t *testing.T) {
	t.Parallel()
	pool := keypool.New([]string{"key-a", "key-b"})
	var (
		mu       sync.Mutex
		seenKeys []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Query().Get("api_key")
		mu.Lock()
		seenKeys = append(seenKeys, key)
		mu.Unlock()
		if key == "key-a" {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("boom"))
			return
		}
		_, _ = w.Write([]byte(`{"esearchresult":{"idlist":[]}}`))
	}))
	defer srv.Close()

	p := pubmed.New(pubmed.Config{
		BaseURL: srv.URL,
		Client:  srv.Client(),
		Keys:    pool,
	})
	if _, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"}); err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	mu.Lock()
	gotKeys := append([]string(nil), seenKeys...)
	mu.Unlock()
	wantKeys := []string{"key-a", "key-b"}
	if !reflect.DeepEqual(gotKeys, wantKeys) {
		t.Fatalf("api keys seen = %v, want %v", gotKeys, wantKeys)
	}
	if got := pool.Failures(0); got != 1 {
		t.Fatalf("pool.Failures(0) = %d, want 1", got)
	}
	if got := p.AvailableKeys(); got != 1 {
		t.Fatalf("AvailableKeys() = %d, want 1", got)
	}
}

func TestSearchKeylessErrorClassification(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		status        int
		retryAfter    string
		body          string
		wantRetryable bool
		wantRetry     time.Duration
		wantBodyPart  string
	}{
		{
			name:          "rate limit parses retry after",
			status:        http.StatusTooManyRequests,
			retryAfter:    "7",
			body:          "slow down",
			wantRetryable: true,
			wantRetry:     7 * time.Second,
			wantBodyPart:  "slow down",
		},
		{
			name:          "server error is retryable",
			status:        http.StatusInternalServerError,
			body:          "upstream exploded",
			wantRetryable: true,
			wantBodyPart:  "upstream exploded",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				mu          sync.Mutex
				efetchCalls int
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/efetch.fcgi" {
					mu.Lock()
					efetchCalls++
					mu.Unlock()
				}
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			p := pubmed.New(pubmed.Config{BaseURL: srv.URL, Client: srv.Client()})
			_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %T %v, want *provider.HTTPError", err, err)
			}
			if httpErr.Provider != "pubmed" || httpErr.Status != tc.status {
				t.Fatalf("HTTPError = %+v, want provider pubmed status %d", httpErr, tc.status)
			}
			if httpErr.Retryable != tc.wantRetryable {
				t.Fatalf("Retryable = %v, want %v", httpErr.Retryable, tc.wantRetryable)
			}
			if httpErr.RetryAfter != tc.wantRetry {
				t.Fatalf("RetryAfter = %v, want %v", httpErr.RetryAfter, tc.wantRetry)
			}
			if !strings.Contains(httpErr.Body, tc.wantBodyPart) {
				t.Fatalf("Body = %q, want to contain %q", httpErr.Body, tc.wantBodyPart)
			}
			mu.Lock()
			defer mu.Unlock()
			if efetchCalls != 0 {
				t.Fatalf("efetch calls = %d, want 0", efetchCalls)
			}
		})
	}
}

func TestCircuitOpenSkipsServer(t *testing.T) {
	t.Parallel()
	breaker := health.NewCircuitBreaker()
	for range 5 {
		breaker.RecordFailure()
	}
	if got := breaker.State(); got != "open" {
		t.Fatalf("breaker.State() = %q, want open", got)
	}
	var (
		mu    sync.Mutex
		calls int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		_, _ = w.Write([]byte(stubIDList))
	}))
	defer srv.Close()

	p := pubmed.New(pubmed.Config{
		BaseURL: srv.URL,
		Client:  srv.Client(),
		Breaker: breaker,
	})
	if got := p.CircuitState(); got != "open" {
		t.Fatalf("CircuitState() = %q, want open", got)
	}
	_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %T %v, want *provider.HTTPError", err, err)
	}
	if httpErr.Provider != "pubmed" || httpErr.Status != http.StatusServiceUnavailable {
		t.Fatalf("HTTPError = %+v, want provider pubmed status 503", httpErr)
	}
	if !httpErr.Retryable || !strings.Contains(httpErr.Body, "circuit open") {
		t.Fatalf("HTTPError = %+v, want retryable circuit open", httpErr)
	}
	if httpErr.RetryAfter <= 0 {
		t.Fatalf("RetryAfter = %v, want positive open window", httpErr.RetryAfter)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 0 {
		t.Fatalf("server calls = %d, want 0 (open circuit must not call upstream)", calls)
	}
}
