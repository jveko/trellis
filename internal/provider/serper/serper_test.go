package serper_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/provider/serper"
)

type recordedRequest struct {
	method string
	path   string
	header http.Header
	body   []byte
}

type requestLog struct {
	mu   sync.Mutex
	reqs []recordedRequest
}

func (l *requestLog) add(r *http.Request) {
	data, _ := io.ReadAll(r.Body)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.reqs = append(l.reqs, recordedRequest{
		method: r.Method,
		path:   r.URL.Path,
		header: r.Header.Clone(),
		body:   append([]byte(nil), data...),
	})
}

func (l *requestLog) snapshot() []recordedRequest {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]recordedRequest(nil), l.reqs...)
}

func (l *requestLog) single(t *testing.T) recordedRequest {
	t.Helper()
	reqs := l.snapshot()
	if len(reqs) != 1 {
		t.Fatalf("requests = %d, want 1", len(reqs))
	}
	return reqs[0]
}

type decodedSearchBody struct {
	Query       string `json:"q"`
	Country     string `json:"gl"`
	Num         int    `json:"num"`
	Autocorrect *bool  `json:"autocorrect"`
	TBS         string `json:"tbs"`
}

func decodeSearchBody(t *testing.T, body []byte) decodedSearchBody {
	t.Helper()
	var decoded decodedSearchBody
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("decode request body: %v", err)
	}
	return decoded
}

func bodyFields(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var fields map[string]any
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Fatalf("decode request body fields: %v", err)
	}
	return fields
}

func writeJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, body)
}

func TestStatusAndCapabilities(t *testing.T) {
	t.Parallel()
	p := serper.New(serper.Config{APIKeys: []string{"k1", "k2"}})
	if p.Name() != "serper" {
		t.Fatalf("Name() = %q, want serper", p.Name())
	}
	caps := p.Capabilities()
	if !caps.Has(provider.CapSearch) {
		t.Fatalf("Capabilities() missing search: %v", caps)
	}
	if len(caps) != 1 {
		t.Fatalf("Capabilities() = %v, want only search", caps)
	}
	for _, other := range []provider.Capability{
		provider.CapExtract, provider.CapAnswer, provider.CapNewsTopic, provider.CapSocial,
	} {
		if caps.Has(other) {
			t.Fatalf("Capabilities() unexpectedly has %q: %v", other, caps)
		}
	}
	if got := p.AvailableKeys(); got != 2 {
		t.Fatalf("AvailableKeys() = %d, want 2", got)
	}
	if got := p.CircuitState(); got != "closed" {
		t.Fatalf("CircuitState() = %q, want closed", got)
	}
}

func TestSearchRequestAndMapping(t *testing.T) {
	t.Parallel()

	t.Run("explicit options and organic mapping", func(t *testing.T) {
		t.Parallel()
		const secret = "serper-secret-token"
		var log requestLog
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			log.add(r)
			writeJSON(w, `{"organic":[`+
				`{"title":"Go","link":"https://go.test","snippet":"snippet text","date":"2026-01-02","position":1},`+
				`{"title":"No URL","link":"","snippet":"only snippet","position":2}],`+
				`"answerBox":{"snippet":"42 apps","title":"Answer","link":"https://answer.test"},`+
				`"knowledgeGraph":{"title":"Go","description":"graph desc"}}`)
		}))
		defer srv.Close()

		p := serper.New(serper.Config{
			APIKeys: []string{secret},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		out, err := p.Search(context.Background(), provider.SearchQuery{
			Query:         "golang",
			MaxResults:    5,
			Country:       "US",
			ExactMatch:    true,
			TimeRange:     "week",
			IncludeAnswer: true,
		})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		rec := log.single(t)
		if rec.method != http.MethodPost || rec.path != "/search" {
			t.Fatalf("request = %s %s, want POST /search", rec.method, rec.path)
		}
		if got := rec.header.Get("X-API-KEY"); got != secret {
			t.Fatalf("X-API-KEY = %q, want %q", got, secret)
		}
		if got := rec.header.Get("Content-Type"); got != "application/json" {
			t.Fatalf("Content-Type = %q, want application/json", got)
		}
		if got := rec.header.Get("Accept"); got != "application/json" {
			t.Fatalf("Accept = %q, want application/json", got)
		}
		fields := bodyFields(t, rec.body)
		for _, want := range []string{"q", "gl", "num", "autocorrect", "tbs"} {
			if _, ok := fields[want]; !ok {
				t.Fatalf("request body = %s, missing field %q", rec.body, want)
			}
		}
		if len(fields) != 5 {
			t.Fatalf("request body fields = %v, want exactly q/gl/num/autocorrect/tbs", fields)
		}
		body := decodeSearchBody(t, rec.body)
		if body.Query != "golang" || body.Country != "us" || body.Num != 5 || body.TBS != "qdr:w" {
			t.Fatalf("request body = %+v", body)
		}
		if body.Autocorrect == nil || *body.Autocorrect {
			t.Fatalf("autocorrect = %v, want false", body.Autocorrect)
		}
		if strings.Contains(string(rec.body), secret) {
			t.Fatalf("request body leaked API key: %s", rec.body)
		}
		if out.Answer != "42 apps" {
			t.Fatalf("Answer = %q, want 42 apps", out.Answer)
		}
		wantResults := []provider.SearchResult{
			{
				Title:     "Go",
				URL:       "https://go.test",
				Snippet:   "snippet text",
				Published: "2026-01-02",
				Provider:  "serper",
				Source:    "web",
			},
			{
				Title:    "No URL",
				URL:      "",
				Snippet:  "only snippet",
				Provider: "serper",
				Source:   "web",
			},
		}
		if !reflect.DeepEqual(out.Results, wantResults) {
			t.Fatalf("Results = %+v, want %+v", out.Results, wantResults)
		}
		wantCitations := []provider.Citation{{Title: "Go", URL: "https://go.test"}}
		if !reflect.DeepEqual(out.Citations, wantCitations) {
			t.Fatalf("Citations = %+v, want %+v", out.Citations, wantCitations)
		}
	})

	t.Run("defaults omit optional fields", func(t *testing.T) {
		t.Parallel()
		var log requestLog
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			log.add(r)
			writeJSON(w, `{"organic":[{"title":"T","link":"https://x.test","snippet":"s"}],`+
				`"answerBox":{"snippet":"ignored"},"knowledgeGraph":{"description":"ignored"}}`)
		}))
		defer srv.Close()

		p := serper.New(serper.Config{
			APIKeys: []string{"tok-1"},
			BaseURL: srv.URL + "/",
			Client:  srv.Client(),
		})
		out, err := p.Search(context.Background(), provider.SearchQuery{Query: "golang"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		rec := log.single(t)
		if rec.method != http.MethodPost || rec.path != "/search" {
			t.Fatalf("request = %s %s, want POST /search", rec.method, rec.path)
		}
		fields := bodyFields(t, rec.body)
		if len(fields) != 2 {
			t.Fatalf("request body fields = %v, want only q/num", fields)
		}
		for _, want := range []string{"q", "num"} {
			if _, ok := fields[want]; !ok {
				t.Fatalf("request body = %s, missing field %q", rec.body, want)
			}
		}
		body := decodeSearchBody(t, rec.body)
		if body.Query != "golang" || body.Num != 10 || body.Country != "" || body.Autocorrect != nil || body.TBS != "" {
			t.Fatalf("default request body = %+v", body)
		}
		if out.Answer != "" {
			t.Fatalf("Answer = %q, want empty when IncludeAnswer is false", out.Answer)
		}
		if len(out.Results) != 1 || out.Results[0].URL != "https://x.test" {
			t.Fatalf("Results = %+v, want one x.test result", out.Results)
		}
	})
}

func TestSearchAnswer(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		response   string
		include    bool
		wantAnswer string
	}{
		{
			name:       "answerBox snippet preferred over knowledge graph",
			response:   `{"answerBox":{"snippet":"42 apps"},"knowledgeGraph":{"description":"graph desc"}}`,
			include:    true,
			wantAnswer: "42 apps",
		},
		{
			name:       "answerBox snippet is trimmed",
			response:   `{"answerBox":{"snippet":"  42 apps  "}}`,
			include:    true,
			wantAnswer: "42 apps",
		},
		{
			name:       "knowledge graph description fallback",
			response:   `{"answerBox":{"snippet":"  "},"knowledgeGraph":{"description":"graph desc"}}`,
			include:    true,
			wantAnswer: "graph desc",
		},
		{
			name:       "knowledge graph fallback when snippet missing",
			response:   `{"answerBox":{},"knowledgeGraph":{"description":"graph desc"}}`,
			include:    true,
			wantAnswer: "graph desc",
		},
		{
			name:       "ignored when IncludeAnswer false",
			response:   `{"answerBox":{"snippet":"42 apps"},"knowledgeGraph":{"description":"graph desc"}}`,
			include:    false,
			wantAnswer: "",
		},
		{
			name:       "empty when no answer data",
			response:   `{"organic":[]}`,
			include:    true,
			wantAnswer: "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeJSON(w, tc.response)
			}))
			defer srv.Close()

			p := serper.New(serper.Config{
				APIKeys: []string{"tok-1"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			out, err := p.Search(context.Background(), provider.SearchQuery{
				Query:         "q",
				IncludeAnswer: tc.include,
			})
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			if out.Answer != tc.wantAnswer {
				t.Fatalf("Answer = %q, want %q", out.Answer, tc.wantAnswer)
			}
		})
	}
}

func TestSearchNewsRoutingAndMapping(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		query    provider.SearchQuery
		wantPath string
	}{
		{name: "default search", query: provider.SearchQuery{Query: "q"}, wantPath: "/search"},
		{name: "mode news", query: provider.SearchQuery{Query: "q", Mode: "news"}, wantPath: "/news"},
		{name: "intent news", query: provider.SearchQuery{Query: "q", Intent: "news"}, wantPath: "/news"},
		{name: "intent status", query: provider.SearchQuery{Query: "q", Intent: "status"}, wantPath: "/news"},
		{
			name:     "sources contains news",
			query:    provider.SearchQuery{Query: "q", Sources: []string{"web", "news"}},
			wantPath: "/news",
		},
		{
			name:     "sources web only",
			query:    provider.SearchQuery{Query: "q", Sources: []string{"web"}},
			wantPath: "/search",
		},
		{name: "trimmed uppercase mode", query: provider.SearchQuery{Query: "q", Mode: " NEWS "}, wantPath: "/news"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var log requestLog
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				log.add(r)
				if r.URL.Path == "/news" {
					writeJSON(w, `{"news":[`+
						`{"title":"N","link":"https://n.test","snippet":"news snippet","date":"2026-03-04","source":"Reuters","position":1},`+
						`{"title":"NoURL","link":"","snippet":"x"}]}`)
					return
				}
				writeJSON(w, `{"organic":[`+
					`{"title":"O","link":"https://o.test","snippet":"web snippet","date":"2026-02-03","position":1},`+
					`{"title":"NoURL","link":"","snippet":"y"}]}`)
			}))
			defer srv.Close()

			p := serper.New(serper.Config{
				APIKeys: []string{"tok-1"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			out, err := p.Search(context.Background(), tc.query)
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			rec := log.single(t)
			if rec.method != http.MethodPost || rec.path != tc.wantPath {
				t.Fatalf("request = %s %s, want POST %s", rec.method, rec.path, tc.wantPath)
			}
			body := decodeSearchBody(t, rec.body)
			if body.Query != "q" || body.Num != 10 {
				t.Fatalf("request body = %+v, want q and default num 10", body)
			}
			var wantResults []provider.SearchResult
			var wantCitations []provider.Citation
			if tc.wantPath == "/news" {
				wantResults = []provider.SearchResult{
					{
						Title:     "N",
						URL:       "https://n.test",
						Snippet:   "news snippet",
						Published: "2026-03-04",
						Provider:  "serper",
						Source:    "web",
					},
					{Title: "NoURL", URL: "", Snippet: "x", Provider: "serper", Source: "web"},
				}
				wantCitations = []provider.Citation{{Title: "N", URL: "https://n.test"}}
			} else {
				wantResults = []provider.SearchResult{
					{
						Title:     "O",
						URL:       "https://o.test",
						Snippet:   "web snippet",
						Published: "2026-02-03",
						Provider:  "serper",
						Source:    "web",
					},
					{Title: "NoURL", URL: "", Snippet: "y", Provider: "serper", Source: "web"},
				}
				wantCitations = []provider.Citation{{Title: "O", URL: "https://o.test"}}
			}
			if !reflect.DeepEqual(out.Results, wantResults) {
				t.Fatalf("Results = %+v, want %+v", out.Results, wantResults)
			}
			if !reflect.DeepEqual(out.Citations, wantCitations) {
				t.Fatalf("Citations = %+v, want %+v", out.Citations, wantCitations)
			}
		})
	}
}

func TestSearchMaxResults(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		maxResults int
		want       int
	}{
		{name: "default zero", maxResults: 0, want: 10},
		{name: "negative defaults", maxResults: -3, want: 10},
		{name: "one stays one", maxResults: 1, want: 1},
		{name: "twenty stays twenty", maxResults: 20, want: 20},
		{name: "above limit clamps", maxResults: 21, want: 20},
		{name: "large clamps", maxResults: 500, want: 20},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var log requestLog
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				log.add(r)
				writeJSON(w, `{}`)
			}))
			defer srv.Close()

			p := serper.New(serper.Config{
				APIKeys: []string{"tok-1"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			if _, err := p.Search(context.Background(), provider.SearchQuery{
				Query:      "q",
				MaxResults: tc.maxResults,
			}); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			rec := log.single(t)
			fields := bodyFields(t, rec.body)
			if len(fields) != 2 {
				t.Fatalf("request body fields = %v, want only q/num", fields)
			}
			body := decodeSearchBody(t, rec.body)
			if body.Query != "q" || body.Num != tc.want {
				t.Fatalf("request body = %+v, want num %d", body, tc.want)
			}
		})
	}
}

func TestSearchCountryNormalization(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		country string
		want    string
	}{
		{name: "US code lowercased", country: "US", want: "us"},
		{name: "lowercase code", country: "us", want: "us"},
		{name: "full name", country: "united states", want: "us"},
		{name: "trimmed full name", country: "  United Kingdom  ", want: "gb"},
		{name: "UK alias maps to gb", country: "UK", want: "gb"},
		{name: "unknown omitted", country: "ZZ", want: ""},
		{name: "empty omitted", country: "", want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var log requestLog
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				log.add(r)
				writeJSON(w, `{}`)
			}))
			defer srv.Close()

			p := serper.New(serper.Config{
				APIKeys: []string{"tok-1"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			if _, err := p.Search(context.Background(), provider.SearchQuery{
				Query:   "q",
				Country: tc.country,
			}); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			rec := log.single(t)
			fields := bodyFields(t, rec.body)
			_, hasCountry := fields["gl"]
			body := decodeSearchBody(t, rec.body)
			if body.Country != tc.want {
				t.Fatalf("gl = %q, want %q", body.Country, tc.want)
			}
			if tc.want == "" && hasCountry {
				t.Fatalf("raw body = %s, must omit gl", rec.body)
			}
			if tc.want != "" && !hasCountry {
				t.Fatalf("raw body = %s, want gl present", rec.body)
			}
		})
	}
}

func TestSearchTimeRange(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		timeRange string
		fromDate  string
		toDate    string
		wantTBS   string
	}{
		{name: "empty omits tbs", wantTBS: ""},
		{name: "day", timeRange: "day", wantTBS: "qdr:d"},
		{name: "week", timeRange: "week", wantTBS: "qdr:w"},
		{name: "trimmed uppercase week", timeRange: " WEEK ", wantTBS: "qdr:w"},
		{name: "month", timeRange: "month", wantTBS: "qdr:m"},
		{name: "year", timeRange: "year", wantTBS: "qdr:y"},
		{
			name:     "date range",
			fromDate: "2026-01-02",
			toDate:   "2026-02-03",
			wantTBS:  "cdr:1,cd_min:01/02/2026,cd_max:02/03/2026",
		},
		{
			name:     "trimmed date range",
			fromDate: " 2026-01-02 ",
			toDate:   " 2026-02-03 ",
			wantTBS:  "cdr:1,cd_min:01/02/2026,cd_max:02/03/2026",
		},
		{
			name:      "time range wins over dates",
			timeRange: "week",
			fromDate:  "2026-01-02",
			toDate:    "2026-02-03",
			wantTBS:   "qdr:w",
		},
		{name: "only from date omitted", fromDate: "2026-01-02", wantTBS: ""},
		{name: "only to date omitted", toDate: "2026-02-03", wantTBS: ""},
		{name: "invalid from date omitted", fromDate: "01/02/2026", toDate: "2026-02-03", wantTBS: ""},
		{name: "invalid to date omitted", fromDate: "2026-01-02", toDate: "2026-13-04", wantTBS: ""},
		{name: "both invalid dates omitted", fromDate: "bad", toDate: "worse", wantTBS: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var log requestLog
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				log.add(r)
				writeJSON(w, `{}`)
			}))
			defer srv.Close()

			p := serper.New(serper.Config{
				APIKeys: []string{"tok-1"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			if _, err := p.Search(context.Background(), provider.SearchQuery{
				Query:     "q",
				TimeRange: tc.timeRange,
				FromDate:  tc.fromDate,
				ToDate:    tc.toDate,
			}); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			rec := log.single(t)
			fields := bodyFields(t, rec.body)
			_, hasTBS := fields["tbs"]
			body := decodeSearchBody(t, rec.body)
			if body.TBS != tc.wantTBS {
				t.Fatalf("tbs = %q, want %q", body.TBS, tc.wantTBS)
			}
			if tc.wantTBS == "" && hasTBS {
				t.Fatalf("raw body = %s, must omit tbs", rec.body)
			}
			if tc.wantTBS != "" && !hasTBS {
				t.Fatalf("raw body = %s, want tbs present", rec.body)
			}
		})
	}
}

func TestSearchErrorsAndKeyRotation(t *testing.T) {
	t.Parallel()

	t.Run("403 unauthorized rotates keys", func(t *testing.T) {
		t.Parallel()
		var log requestLog
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			log.add(r)
			if len(log.snapshot()) == 1 {
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"message":"Unauthorized","statusCode":403}`)
				return
			}
			writeJSON(w, `{"organic":[{"title":"T","link":"https://x.test","snippet":"s"}]}`)
		}))
		defer srv.Close()

		p := serper.New(serper.Config{
			APIKeys: []string{"serper-first", "serper-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if len(out.Results) != 1 || out.Results[0].URL != "https://x.test" {
			t.Fatalf("Results = %+v, want one x.test result", out.Results)
		}
		reqs := log.snapshot()
		if len(reqs) != 2 {
			t.Fatalf("requests = %d, want 2", len(reqs))
		}
		gotKeys := []string{reqs[0].header.Get("X-API-KEY"), reqs[1].header.Get("X-API-KEY")}
		if !reflect.DeepEqual(gotKeys, []string{"serper-first", "serper-second"}) {
			t.Fatalf("X-API-KEY sequence = %v, want [serper-first serper-second]", gotKeys)
		}
		if got := p.AvailableKeys(); got != 1 {
			t.Fatalf("AvailableKeys() = %d, want 1 (first key cooling)", got)
		}
	})

	t.Run("401 rotates keys", func(t *testing.T) {
		t.Parallel()
		var log requestLog
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			log.add(r)
			if len(log.snapshot()) == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"message":"Unauthorized","statusCode":401}`)
				return
			}
			writeJSON(w, `{"organic":[{"title":"T","link":"https://x.test","snippet":"s"}]}`)
		}))
		defer srv.Close()

		p := serper.New(serper.Config{
			APIKeys: []string{"serper-first", "serper-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if len(out.Results) != 1 {
			t.Fatalf("Results = %+v, want one result", out.Results)
		}
		reqs := log.snapshot()
		if len(reqs) != 2 {
			t.Fatalf("requests = %d, want 2", len(reqs))
		}
		gotKeys := []string{reqs[0].header.Get("X-API-KEY"), reqs[1].header.Get("X-API-KEY")}
		if !reflect.DeepEqual(gotKeys, []string{"serper-first", "serper-second"}) {
			t.Fatalf("X-API-KEY sequence = %v, want [serper-first serper-second]", gotKeys)
		}
		if got := p.AvailableKeys(); got != 1 {
			t.Fatalf("AvailableKeys() = %d, want 1 (first key cooling)", got)
		}
	})

	t.Run("403 non-auth is terminal", func(t *testing.T) {
		t.Parallel()
		var log requestLog
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			log.add(r)
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"message":"Not enough credits","statusCode":403}`)
		}))
		defer srv.Close()

		p := serper.New(serper.Config{
			APIKeys: []string{"serper-first", "serper-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		if err == nil {
			t.Fatal("Search() error = nil, want error")
		}
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "serper" || httpErr.Status != http.StatusForbidden || httpErr.Retryable {
			t.Fatalf("HTTPError = %+v, want non-retryable serper 403", *httpErr)
		}
		if !strings.Contains(httpErr.Body, "Not enough credits") {
			t.Fatalf("HTTPError.Body = %q, want envelope message", httpErr.Body)
		}
		reqs := log.snapshot()
		if len(reqs) != 1 || reqs[0].header.Get("X-API-KEY") != "serper-first" {
			t.Fatalf("requests = %d, want single request with first key", len(reqs))
		}
		if got := p.AvailableKeys(); got != 2 {
			t.Fatalf("AvailableKeys() = %d, want 2 (403 must not penalize keys)", got)
		}
	})

	t.Run("400 is terminal validation error", func(t *testing.T) {
		t.Parallel()
		var log requestLog
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			log.add(r)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"message":"Bad Search Request","statusCode":400}`)
		}))
		defer srv.Close()

		p := serper.New(serper.Config{
			APIKeys: []string{"serper-first", "serper-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		if err == nil {
			t.Fatal("Search() error = nil, want error")
		}
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "serper" || httpErr.Status != http.StatusBadRequest || httpErr.Retryable {
			t.Fatalf("HTTPError = %+v, want non-retryable serper 400", *httpErr)
		}
		if reqs := log.snapshot(); len(reqs) != 1 {
			t.Fatalf("requests = %d, want 1", len(reqs))
		}
		if got := p.AvailableKeys(); got != 2 {
			t.Fatalf("AvailableKeys() = %d, want 2 (400 must not penalize keys)", got)
		}
	})

	t.Run("429 exhausts all keys", func(t *testing.T) {
		t.Parallel()
		var log requestLog
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			log.add(r)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"message":"Too many requests","statusCode":429}`)
		}))
		defer srv.Close()

		p := serper.New(serper.Config{
			APIKeys: []string{"serper-first", "serper-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		if err == nil {
			t.Fatal("Search() error = nil, want error")
		}
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "serper" || httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable {
			t.Fatalf("HTTPError = %+v, want retryable serper 429", *httpErr)
		}
		reqs := log.snapshot()
		if len(reqs) != 2 {
			t.Fatalf("requests = %d, want 2", len(reqs))
		}
		gotKeys := []string{reqs[0].header.Get("X-API-KEY"), reqs[1].header.Get("X-API-KEY")}
		if !reflect.DeepEqual(gotKeys, []string{"serper-first", "serper-second"}) {
			t.Fatalf("X-API-KEY sequence = %v, want [serper-first serper-second]", gotKeys)
		}
		if got := p.AvailableKeys(); got != 0 {
			t.Fatalf("AvailableKeys() = %d, want 0 (both keys exhausted)", got)
		}
	})

	t.Run("402 exhausts all keys", func(t *testing.T) {
		t.Parallel()
		var log requestLog
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			log.add(r)
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = io.WriteString(w, `{"message":"Not enough credits","statusCode":402}`)
		}))
		defer srv.Close()

		p := serper.New(serper.Config{
			APIKeys: []string{"serper-first", "serper-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		if err == nil {
			t.Fatal("Search() error = nil, want error")
		}
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Status != http.StatusPaymentRequired || !httpErr.Retryable {
			t.Fatalf("HTTPError = %+v, want retryable serper 402", *httpErr)
		}
		if reqs := log.snapshot(); len(reqs) != 2 {
			t.Fatalf("requests = %d, want 2", len(reqs))
		}
		if got := p.AvailableKeys(); got != 0 {
			t.Fatalf("AvailableKeys() = %d, want 0 (both keys exhausted)", got)
		}
	})

	t.Run("5xx retries next key", func(t *testing.T) {
		t.Parallel()
		var log requestLog
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			log.add(r)
			if len(log.snapshot()) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"message":"Service unavailable","statusCode":503}`)
				return
			}
			writeJSON(w, `{"organic":[{"title":"T","link":"https://x.test","snippet":"s"}]}`)
		}))
		defer srv.Close()

		p := serper.New(serper.Config{
			APIKeys: []string{"serper-first", "serper-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if len(out.Results) != 1 || out.Results[0].URL != "https://x.test" {
			t.Fatalf("Results = %+v, want one x.test result", out.Results)
		}
		reqs := log.snapshot()
		if len(reqs) != 2 {
			t.Fatalf("requests = %d, want 2", len(reqs))
		}
		gotKeys := []string{reqs[0].header.Get("X-API-KEY"), reqs[1].header.Get("X-API-KEY")}
		if !reflect.DeepEqual(gotKeys, []string{"serper-first", "serper-second"}) {
			t.Fatalf("X-API-KEY sequence = %v, want [serper-first serper-second]", gotKeys)
		}
		if got := p.AvailableKeys(); got != 1 {
			t.Fatalf("AvailableKeys() = %d, want 1 (first key cooling)", got)
		}
	})

	t.Run("error redacts API key", func(t *testing.T) {
		t.Parallel()
		const secret = "serper-secret-key"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"message":"invalid key `+secret+`","statusCode":401}`)
		}))
		defer srv.Close()

		p := serper.New(serper.Config{
			APIKeys: []string{secret},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		if err == nil {
			t.Fatal("Search() error = nil, want error")
		}
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) || httpErr.Status != http.StatusUnauthorized {
			t.Fatalf("error = %v, want HTTPError 401", err)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error leaked API key: %v", err)
		}
		if !strings.Contains(err.Error(), "[redacted]") {
			t.Fatalf("error = %v, want redacted marker", err)
		}
	})
}
