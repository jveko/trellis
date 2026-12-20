package xai_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/provider/xai"
)

type responsesRequestBody struct {
	Model string `json:"model"`
	Input []struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	} `json:"input"`
	Tools []struct {
		Type             string   `json:"type"`
		AllowedDomains   []string `json:"allowed_domains"`
		ExcludedDomains  []string `json:"excluded_domains"`
		AllowedXHandles  []string `json:"allowed_x_handles"`
		ExcludedXHandles []string `json:"excluded_x_handles"`
		FromDate         string   `json:"from_date"`
		ToDate           string   `json:"to_date"`
	} `json:"tools"`
	Include []string `json:"include"`
	Store   bool     `json:"store"`
}

func TestStatusAndCapabilities(t *testing.T) {
	t.Parallel()
	p := xai.New(xai.Config{APIKeys: []string{"k1", "k2"}})
	if p.Name() != "xai" {
		t.Fatalf("Name() = %q, want xai", p.Name())
	}
	caps := p.Capabilities()
	for _, want := range []provider.Capability{provider.CapSearch, provider.CapSocial} {
		if !caps.Has(want) {
			t.Fatalf("Capabilities() missing %q: %v", want, caps)
		}
	}
	if caps.Has(provider.CapExtract) || caps.Has(provider.CapAnswer) || caps.Has(provider.CapNewsTopic) {
		t.Fatalf("Capabilities() = %v, want only search/social", caps)
	}
	if got := p.AvailableKeys(); got != 2 {
		t.Fatalf("AvailableKeys() = %d, want 2", got)
	}
	if got := p.CircuitState(); got != "closed" {
		t.Fatalf("CircuitState() = %q, want closed", got)
	}
}

func TestSearchRequestOptions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		configModel   string
		q             provider.SearchQuery
		wantModel     string
		wantTools     []string
		wantAllowed   []string
		wantExcluded  []string
		wantAllowedX  []string
		wantExcludedX []string
		wantFromDate  string
		wantToDate    string
		wantPrompt    string
		notInPrompt   []string
	}{
		{
			name:        "web only defaults to grok-4.7",
			q:           provider.SearchQuery{Query: "golang", MaxResults: 5, Sources: []string{"web"}},
			wantModel:   "grok-4.7",
			wantTools:   []string{"web_search"},
			wantPrompt:  "Return up to 5 relevant results with concise sourcing.",
			notInPrompt: []string{"Search on X (Twitter)"},
		},
		{
			name:        "custom model",
			configModel: "grok-custom",
			q:           provider.SearchQuery{Query: "q", Sources: []string{"web"}},
			wantModel:   "grok-custom",
			wantTools:   []string{"web_search"},
			wantPrompt:  "Return up to 10 relevant results with concise sourcing.",
		},
		{
			name: "allowed domains capped at five and wins over excluded",
			q: provider.SearchQuery{
				Query:          "q",
				Sources:        []string{"web"},
				IncludeDomains: []string{"1.com", "2.com", "3.com", "4.com", "5.com", "6.com", "7.com"},
				ExcludeDomains: []string{"x.com"},
			},
			wantModel:   "grok-4.7",
			wantTools:   []string{"web_search"},
			wantAllowed: []string{"1.com", "2.com", "3.com", "4.com", "5.com"},
			wantPrompt:  "Return up to 10 relevant results with concise sourcing.",
		},
		{
			name: "excluded domains capped at five",
			q: provider.SearchQuery{
				Query:          "q",
				Sources:        []string{"web"},
				ExcludeDomains: []string{"1.com", "2.com", "3.com", "4.com", "5.com", "6.com", "7.com"},
			},
			wantModel:    "grok-4.7",
			wantTools:    []string{"web_search"},
			wantExcluded: []string{"1.com", "2.com", "3.com", "4.com", "5.com"},
			wantPrompt:   "Return up to 10 relevant results with concise sourcing.",
		},
		{
			name:        "x only sends x_search tool and no web source note",
			q:           provider.SearchQuery{Query: "q", Sources: []string{"x"}},
			wantModel:   "grok-4.7",
			wantTools:   []string{"x_search"},
			wantPrompt:  "Search on X (Twitter)",
			notInPrompt: []string{"You may also include relevant web sources when useful."},
		},
		{
			name:       "x and web sends web then x tool and notes web sources",
			q:          provider.SearchQuery{Query: "q", Sources: []string{"web", "x"}},
			wantModel:  "grok-4.7",
			wantTools:  []string{"web_search", "x_search"},
			wantPrompt: "You may also include relevant web sources when useful.",
		},
		{
			name: "web and x preserves web domain filters",
			q: provider.SearchQuery{
				Query:          "q",
				Sources:        []string{"web", "x"},
				IncludeDomains: []string{"keep.test"},
				ExcludeDomains: []string{"drop.test"},
			},
			wantModel:   "grok-4.7",
			wantTools:   []string{"web_search", "x_search"},
			wantAllowed: []string{"keep.test"},
			wantPrompt:  "You may also include relevant web sources when useful.",
		},
		{
			name:        "no sources has empty tools",
			q:           provider.SearchQuery{Query: "q"},
			wantModel:   "grok-4.7",
			wantTools:   nil,
			wantPrompt:  "Return up to 10 relevant results with concise sourcing.",
			notInPrompt: []string{"Search on X (Twitter)"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				gotBody responsesRequestBody
				rawBody []byte
				gotAuth string
				gotCT   string
				gotAcc  string
				gotMeth string
				gotPath string
				done    = make(chan struct{})
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				gotMeth = r.Method
				gotPath = r.URL.Path
				gotAuth = r.Header.Get("Authorization")
				gotCT = r.Header.Get("Content-Type")
				gotAcc = r.Header.Get("Accept")
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read body: %v", err)
				}
				rawBody = data
				if err := json.Unmarshal(data, &gotBody); err != nil {
					t.Errorf("decode body: %v", err)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"output_text":"ok","citations":[]}`)
			}))
			defer srv.Close()

			p := xai.New(xai.Config{
				APIKeys: []string{"x-key"},
				BaseURL: srv.URL + "/",
				Client:  srv.Client(),
				Model:   tc.configModel,
			})
			out, err := p.Search(context.Background(), tc.q)
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			<-done
			if gotMeth != http.MethodPost || gotPath != "/responses" {
				t.Fatalf("request = %s %s, want POST /responses", gotMeth, gotPath)
			}
			if gotAuth != "Bearer x-key" || gotCT != "application/json" || gotAcc != "application/json" {
				t.Fatalf("headers Authorization=%q Content-Type=%q Accept=%q", gotAuth, gotCT, gotAcc)
			}
			if gotBody.Model != tc.wantModel {
				t.Fatalf("model = %q, want %q", gotBody.Model, tc.wantModel)
			}
			if gotBody.Store {
				t.Fatal("store = true, want false")
			}
			if !reflect.DeepEqual(gotBody.Include, []string{"no_inline_citations"}) {
				t.Fatalf("include = %v, want [no_inline_citations]", gotBody.Include)
			}
			if !strings.Contains(string(rawBody), `"include":["no_inline_citations"]`) {
				t.Fatalf("raw body = %s, want include no_inline_citations", rawBody)
			}
			if len(gotBody.Input) != 1 || gotBody.Input[0].Role != "user" {
				t.Fatalf("input = %+v, want single user message", gotBody.Input)
			}
			prompt := gotBody.Input[0].Content
			if !strings.Contains(prompt, tc.q.Query) {
				t.Fatalf("prompt = %q, want query %q", prompt, tc.q.Query)
			}
			if tc.wantPrompt != "" && !strings.Contains(prompt, tc.wantPrompt) {
				t.Fatalf("prompt = %q, want substring %q", prompt, tc.wantPrompt)
			}
			for _, unwanted := range tc.notInPrompt {
				if strings.Contains(prompt, unwanted) {
					t.Fatalf("prompt = %q, must not contain %q", prompt, unwanted)
				}
			}
			if len(gotBody.Tools) != len(tc.wantTools) {
				t.Fatalf("tools = %+v, want tool types %v", gotBody.Tools, tc.wantTools)
			}
			for i, wantType := range tc.wantTools {
				if gotBody.Tools[i].Type != wantType {
					t.Fatalf("tools[%d].Type = %q, want %q", i, gotBody.Tools[i].Type, wantType)
				}
			}
			if len(tc.wantTools) == 0 && !strings.Contains(string(rawBody), `"tools":[]`) {
				t.Fatalf("raw body = %s, want explicit empty tools array", rawBody)
			}
			for i, tool := range gotBody.Tools {
				switch tool.Type {
				case "web_search":
					if !reflect.DeepEqual(tool.AllowedDomains, tc.wantAllowed) {
						t.Fatalf("tools[%d].allowed_domains = %v, want %v", i, tool.AllowedDomains, tc.wantAllowed)
					}
					if !reflect.DeepEqual(tool.ExcludedDomains, tc.wantExcluded) {
						t.Fatalf("tools[%d].excluded_domains = %v, want %v", i, tool.ExcludedDomains, tc.wantExcluded)
					}
				case "x_search":
					if !reflect.DeepEqual(tool.AllowedXHandles, tc.wantAllowedX) {
						t.Fatalf("tools[%d].allowed_x_handles = %v, want %v", i, tool.AllowedXHandles, tc.wantAllowedX)
					}
					if !reflect.DeepEqual(tool.ExcludedXHandles, tc.wantExcludedX) {
						t.Fatalf("tools[%d].excluded_x_handles = %v, want %v", i, tool.ExcludedXHandles, tc.wantExcludedX)
					}
					if tool.FromDate != tc.wantFromDate || tool.ToDate != tc.wantToDate {
						t.Fatalf("tools[%d] from_date=%q to_date=%q, want %q/%q",
							i, tool.FromDate, tool.ToDate, tc.wantFromDate, tc.wantToDate)
					}
				}
			}
			if out.Answer != "ok" {
				t.Fatalf("Answer = %q, want ok", out.Answer)
			}
		})
	}
}

func TestXSearchToolParameters(t *testing.T) {
	t.Parallel()
	manyHandles := make([]string, 25)
	manyWant := make([]string, 20)
	for i := range manyHandles {
		manyHandles[i] = fmt.Sprintf("@user%d", i+1)
		if i < 20 {
			manyWant[i] = fmt.Sprintf("user%d", i+1)
		}
	}
	tests := []struct {
		name         string
		q            provider.SearchQuery
		wantAllowed  []string
		wantExcluded []string
		wantFromDate string
		wantToDate   string
		wantAbsent   []string
	}{
		{
			name: "handles trimmed stripped deduped case-insensitively and blanks skipped",
			q: provider.SearchQuery{
				Query:           "q",
				Sources:         []string{"x"},
				AllowedXHandles: []string{" @alice ", "bob", "@ALICE", "", "   ", "@", "@bob", "\t@Carol\n"},
			},
			wantAllowed: []string{"alice", "bob", "Carol"},
			wantAbsent:  []string{"excluded_x_handles", "from_date", "to_date"},
		},
		{
			name: "more than twenty handles capped at twenty",
			q: provider.SearchQuery{
				Query:           "q",
				Sources:         []string{"x"},
				AllowedXHandles: manyHandles,
			},
			wantAllowed: manyWant,
			wantAbsent:  []string{"excluded_x_handles"},
		},
		{
			name: "allowed handles win and only allowed field emitted",
			q: provider.SearchQuery{
				Query:            "q",
				Sources:          []string{"x"},
				AllowedXHandles:  []string{" @alice "},
				ExcludedXHandles: []string{"@bob"},
			},
			wantAllowed: []string{"alice"},
			wantAbsent:  []string{"excluded_x_handles"},
		},
		{
			name: "excluded handles emitted when no allowed",
			q: provider.SearchQuery{
				Query:            "q",
				Sources:          []string{"x"},
				ExcludedXHandles: []string{"@carol", "dave", "@CAROL", "  "},
			},
			wantExcluded: []string{"carol", "dave"},
			wantAbsent:   []string{"allowed_x_handles"},
		},
		{
			name: "blank allowed handles do not suppress excluded handles",
			q: provider.SearchQuery{
				Query:            "q",
				Sources:          []string{"x"},
				AllowedXHandles:  []string{" ", "@", "\t"},
				ExcludedXHandles: []string{"@bob"},
			},
			wantExcluded: []string{"bob"},
			wantAbsent:   []string{"allowed_x_handles"},
		},
		{
			name: "dates passed trimmed",
			q: provider.SearchQuery{
				Query:    "q",
				Sources:  []string{"x"},
				FromDate: "  2026-01-01  ",
				ToDate:   "\t2026-02-28 ",
			},
			wantFromDate: "2026-01-01",
			wantToDate:   "2026-02-28",
			wantAbsent:   []string{"allowed_x_handles", "excluded_x_handles"},
		},
		{
			name: "empty dates omitted",
			q: provider.SearchQuery{
				Query:    "q",
				Sources:  []string{"x"},
				FromDate: "   ",
				ToDate:   "\t\n",
			},
			wantAbsent: []string{"from_date", "to_date"},
		},
		{
			name: "invalid dates omitted",
			q: provider.SearchQuery{
				Query:    "q",
				Sources:  []string{"x"},
				FromDate: "2026-13-40",
				ToDate:   "not-a-date",
			},
			wantAbsent: []string{"from_date", "to_date"},
		},
		{
			name: "mixed valid and invalid dates keep only valid",
			q: provider.SearchQuery{
				Query:    "q",
				Sources:  []string{"x"},
				FromDate: " 2026-01-01 ",
				ToDate:   "2026-02-30",
			},
			wantFromDate: "2026-01-01",
			wantAbsent:   []string{"to_date"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				gotBody responsesRequestBody
				rawBody []byte
				done    = make(chan struct{})
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read body: %v", err)
				}
				rawBody = data
				if err := json.Unmarshal(data, &gotBody); err != nil {
					t.Errorf("decode body: %v", err)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"output_text":"ok"}`)
			}))
			defer srv.Close()

			p := xai.New(xai.Config{
				APIKeys: []string{"x-key"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			if _, err := p.Search(context.Background(), tc.q); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			<-done
			if len(gotBody.Tools) != 1 || gotBody.Tools[0].Type != "x_search" {
				t.Fatalf("tools = %+v, want single x_search tool", gotBody.Tools)
			}
			tool := gotBody.Tools[0]
			if !reflect.DeepEqual(tool.AllowedXHandles, tc.wantAllowed) {
				t.Fatalf("allowed_x_handles = %v, want %v", tool.AllowedXHandles, tc.wantAllowed)
			}
			if !reflect.DeepEqual(tool.ExcludedXHandles, tc.wantExcluded) {
				t.Fatalf("excluded_x_handles = %v, want %v", tool.ExcludedXHandles, tc.wantExcluded)
			}
			if tool.FromDate != tc.wantFromDate || tool.ToDate != tc.wantToDate {
				t.Fatalf("from_date=%q to_date=%q, want %q/%q", tool.FromDate, tool.ToDate, tc.wantFromDate, tc.wantToDate)
			}
			for _, key := range tc.wantAbsent {
				if strings.Contains(string(rawBody), `"`+key+`"`) {
					t.Fatalf("raw body = %s, must omit %q", rawBody, key)
				}
			}
		})
	}
}

func TestXPromptHandlesAndDates(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		q       provider.SearchQuery
		want    []string
		notWant []string
	}{
		{
			name: "allowed handles and date range",
			q: provider.SearchQuery{
				Query:           "topic",
				MaxResults:      7,
				Sources:         []string{"x"},
				AllowedXHandles: []string{"@alice", "bob"},
				FromDate:        "2026-01-01",
				ToDate:          "2026-01-31",
			},
			want: []string{
				"Search on X (Twitter) for recent posts and discussions about this query. Prefer x.com post URLs as sources.",
				"Prefer posts from these handles: @alice, @bob.",
				"Prefer posts in this date range: from 2026-01-01 to 2026-01-31.",
				"Return up to 7 relevant results with concise sourcing.",
			},
			notWant: []string{"Ignore posts from these handles"},
		},
		{
			name: "excluded handles",
			q: provider.SearchQuery{
				Query:            "topic",
				Sources:          []string{"x"},
				ExcludedXHandles: []string{"@carol", "dave"},
			},
			want: []string{
				"Ignore posts from these handles: @carol, @dave.",
			},
			notWant: []string{"Prefer posts from these handles"},
		},
		{
			name: "allowed handles win over excluded handles",
			q: provider.SearchQuery{
				Query:            "topic",
				Sources:          []string{"x"},
				AllowedXHandles:  []string{"alice"},
				ExcludedXHandles: []string{"bob"},
			},
			want:    []string{"Prefer posts from these handles: @alice."},
			notWant: []string{"Ignore posts from these handles"},
		},
		{
			name: "from date only",
			q: provider.SearchQuery{
				Query:    "topic",
				Sources:  []string{"x"},
				FromDate: "2026-05-01",
			},
			want: []string{"Prefer posts in this date range: from 2026-05-01."},
		},
		{
			name: "to date only",
			q: provider.SearchQuery{
				Query:   "topic",
				Sources: []string{"x"},
				ToDate:  "2026-05-31",
			},
			want: []string{"Prefer posts in this date range: to 2026-05-31."},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				gotBody responsesRequestBody
				done    = make(chan struct{})
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read body: %v", err)
				} else if err := json.Unmarshal(data, &gotBody); err != nil {
					t.Errorf("decode body: %v", err)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"output_text":"ok"}`)
			}))
			defer srv.Close()

			p := xai.New(xai.Config{
				APIKeys: []string{"x-key"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			if _, err := p.Search(context.Background(), tc.q); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			<-done
			if len(gotBody.Input) != 1 {
				t.Fatalf("input = %+v, want one message", gotBody.Input)
			}
			prompt := gotBody.Input[0].Content
			for _, want := range tc.want {
				if !strings.Contains(prompt, want) {
					t.Fatalf("prompt = %q, want substring %q", prompt, want)
				}
			}
			for _, unwanted := range tc.notWant {
				if strings.Contains(prompt, unwanted) {
					t.Fatalf("prompt = %q, must not contain %q", prompt, unwanted)
				}
			}
		})
	}
}

func TestOutputMappingAndCitations(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		response      string
		wantAnswer    string
		wantCitations []provider.Citation
	}{
		{
			name:          "output_text wins over output",
			response:      `{"output_text":"answer text","output":["ignored"],"citations":[{"url":"https://a.test","title":"A"}]}`,
			wantAnswer:    "answer text",
			wantCitations: []provider.Citation{{Title: "A", URL: "https://a.test"}},
		},
		{
			name:          "parts flattened with newlines",
			response:      `{"output_text":null,"output":["plain string",{"content":"content string"},{"content":[{"text":"part one"},{"text":{"value":"part two"}},{"other":"ignored"},{"text":123}]}],"citations":[]}`,
			wantAnswer:    "plain string\ncontent string\npart one\npart two",
			wantCitations: []provider.Citation{},
		},
		{
			name:          "non-array output yields no answer",
			response:      `{"output":"not-array","citations":[]}`,
			wantAnswer:    "",
			wantCitations: []provider.Citation{},
		},
		{
			name: "citations dedupe top-level and annotations",
			response: `{` +
				`"output_text":"ans",` +
				`"citations":[` +
				`{"url":"https://a.test","title":"Top A"},` +
				`{"url":"","title":"Empty"},` +
				`{"url":"https://b.test","title":"Top B"},` +
				`{"url":"https://a.test","title":"Dup A"}],` +
				`"output":[{"content":[{"text":"x","annotations":[` +
				`{"type":"url_citation","url":"https://a.test","title":"Ann A"},` +
				`{"type":"url_citation","url":"https://c.test","title":"1"},` +
				`{"type":"other","url":"https://d.test","title":"Other"},` +
				`{"type":"url_citation","url":"","title":"EmptyAnn"}]}]}]}`,
			wantAnswer: "ans",
			wantCitations: []provider.Citation{
				{Title: "Top A", URL: "https://a.test"},
				{Title: "Top B", URL: "https://b.test"},
				{Title: "", URL: "https://c.test"},
			},
		},
		{
			name:       "top-level citation URL strings parsed and trimmed",
			response:   `{"output_text":"ans","citations":["https://a.test"," https://b.test ","","https://a.test",{"url":"https://c.test","title":"C"}]}`,
			wantAnswer: "ans",
			wantCitations: []provider.Citation{
				{Title: "", URL: "https://a.test"},
				{Title: "", URL: "https://b.test"},
				{Title: "C", URL: "https://c.test"},
			},
		},
		{
			name:       "annotation url_citation titles ignored",
			response:   `{"output_text":"ans","output":[{"content":[{"text":"x","annotations":[{"type":"url_citation","url":"https://c.test","title":"1"},{"type":"url_citation","url":"https://d.test","title":"2"}]}]}]}`,
			wantAnswer: "ans",
			wantCitations: []provider.Citation{
				{Title: "", URL: "https://c.test"},
				{Title: "", URL: "https://d.test"},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.response)
			}))
			defer srv.Close()

			p := xai.New(xai.Config{
				APIKeys: []string{"x-key"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			if out.Answer != tc.wantAnswer {
				t.Fatalf("Answer = %q, want %q", out.Answer, tc.wantAnswer)
			}
			if !reflect.DeepEqual(out.Citations, tc.wantCitations) {
				t.Fatalf("Citations = %+v, want %+v", out.Citations, tc.wantCitations)
			}
			if len(out.Results) != len(tc.wantCitations) {
				t.Fatalf("len(Results) = %d, want %d", len(out.Results), len(tc.wantCitations))
			}
			for i, citation := range tc.wantCitations {
				result := out.Results[i]
				if result.Provider != "xai" || result.Source != "web" ||
					result.Title != citation.Title || result.URL != citation.URL {
					t.Fatalf("result[%d] = %+v, want citation %+v as xai/web", i, result, citation)
				}
			}
		})
	}
}

func TestResultSourceMapping(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		sources    []string
		wantSource string
	}{
		{name: "no sources defaults web", sources: nil, wantSource: "web"},
		{name: "web only", sources: []string{"web"}, wantSource: "web"},
		{name: "x only", sources: []string{"x"}, wantSource: "x"},
		{name: "web and x prefers x", sources: []string{"web", "x"}, wantSource: "x"},
		{name: "x and web prefers x", sources: []string{"x", "web"}, wantSource: "x"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"output_text":"ans","citations":[{"url":"https://a.test","title":"A"}]}`)
			}))
			defer srv.Close()
			p := xai.New(xai.Config{
				APIKeys: []string{"x-key"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q", Sources: tc.sources})
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			if len(out.Results) != 1 {
				t.Fatalf("Results = %+v, want 1", out.Results)
			}
			result := out.Results[0]
			if result.Source != tc.wantSource || result.Provider != "xai" ||
				result.Title != "A" || result.URL != "https://a.test" {
				t.Fatalf("result = %+v, want source %q", result, tc.wantSource)
			}
			if out.Answer != "ans" {
				t.Fatalf("Answer = %q, want ans", out.Answer)
			}
		})
	}
}

func TestSearchMultiKeyFailoverOn429(t *testing.T) {
	t.Parallel()
	var (
		mu    sync.Mutex
		auths []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auths = append(auths, r.Header.Get("Authorization"))
		n := len(auths)
		mu.Unlock()
		if n == 1 {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, "rate limited")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"output_text":"ok"}`)
	}))
	defer srv.Close()

	p := xai.New(xai.Config{
		APIKeys: []string{"x-first", "x-second"},
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if out.Answer != "ok" {
		t.Fatalf("Answer = %q, want ok", out.Answer)
	}
	mu.Lock()
	gotAuths := append([]string(nil), auths...)
	mu.Unlock()
	want := []string{"Bearer x-first", "Bearer x-second"}
	if !reflect.DeepEqual(gotAuths, want) {
		t.Fatalf("Authorization sequence = %v, want %v", gotAuths, want)
	}
	if got := p.AvailableKeys(); got != 1 {
		t.Fatalf("AvailableKeys() = %d, want 1 after 429 cooling", got)
	}
}

func TestSynthesizeRequestPromptAndSources(t *testing.T) {
	t.Parallel()
	var (
		gotBody responsesRequestBody
		rawBody []byte
		gotAuth string
		gotCT   string
		gotAcc  string
		gotMeth string
		gotPath string
		done    = make(chan struct{})
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		gotMeth = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotCT = r.Header.Get("Content-Type")
		gotAcc = r.Header.Get("Accept")
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		rawBody = data
		if err := json.Unmarshal(data, &gotBody); err != nil {
			t.Errorf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"output_text":"  Answer [1].  "}`)
	}))
	defer srv.Close()

	longContent := strings.Repeat("z", 1300)
	citations := []provider.Citation{
		{Title: "First Source", URL: "https://a.test/1", Content: "content one"},
		{Title: "Second Source", URL: "https://b.test/2", Snippet: "snippet two"},
		{Title: "Long Source", URL: "https://c.test/3", Content: longContent},
		{Title: "Both Fields", URL: "https://d.test/4", Content: "content wins", Snippet: "snippet loses"},
	}
	p := xai.New(xai.Config{
		APIKeys: []string{"x-key"},
		BaseURL: srv.URL + "/",
		Client:  srv.Client(),
		Model:   "grok-synth",
	})
	answer, err := p.Synthesize(context.Background(), "  what happened?  ", citations)
	if err != nil {
		t.Fatalf("Synthesize() error = %v", err)
	}
	<-done
	if answer != "Answer [1]." {
		t.Fatalf("Synthesize() answer = %q, want %q", answer, "Answer [1].")
	}
	if gotMeth != http.MethodPost || gotPath != "/responses" {
		t.Fatalf("request = %s %s, want POST /responses", gotMeth, gotPath)
	}
	if gotAuth != "Bearer x-key" || gotCT != "application/json" || gotAcc != "application/json" {
		t.Fatalf("headers Authorization=%q Content-Type=%q Accept=%q", gotAuth, gotCT, gotAcc)
	}
	if gotBody.Model != "grok-synth" {
		t.Fatalf("model = %q, want grok-synth", gotBody.Model)
	}
	if gotBody.Store {
		t.Fatal("store = true, want false")
	}
	if len(gotBody.Tools) != 0 {
		t.Fatalf("tools = %+v, want empty", gotBody.Tools)
	}
	if !strings.Contains(string(rawBody), `"tools":[]`) {
		t.Fatalf("raw body = %s, want explicit empty tools array", rawBody)
	}
	if strings.Contains(string(rawBody), "web_search") {
		t.Fatalf("raw body = %s, must not include web_search tool", rawBody)
	}
	if len(gotBody.Input) != 1 || gotBody.Input[0].Role != "user" {
		t.Fatalf("input = %+v, want single user message", gotBody.Input)
	}
	prompt := gotBody.Input[0].Content
	mustContain := []string{
		"Question: what happened?",
		"[1] First Source — https://a.test/1",
		"content one",
		"[2] Second Source — https://b.test/2",
		"snippet two",
		"[3] Long Source — https://c.test/3",
		"[4] Both Fields — https://d.test/4",
		"content wins",
		"using ONLY these sources",
		"Cite every claim with [i]",
		strings.Repeat("z", 1200),
	}
	for _, want := range mustContain {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "snippet loses") {
		t.Fatalf("prompt used snippet instead of content:\n%s", prompt)
	}
	if strings.Contains(prompt, strings.Repeat("z", 1201)) {
		t.Fatal("prompt did not truncate long source content to 1200 runes")
	}
}

func TestSynthesizeResponseForms(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		response string
		want     string
		wantErr  bool
	}{
		{
			name:     "output_text trimmed",
			response: `{"output_text":"  direct answer  "}`,
			want:     "direct answer",
		},
		{
			name:     "output parts flattened",
			response: `{"output_text":null,"output":["first",{"content":"second"},{"content":[{"text":"third"},{"text":{"value":"fourth"}}]}]}`,
			want:     "first\nsecond\nthird\nfourth",
		},
		{
			name:     "empty response",
			response: `{}`,
			wantErr:  true,
		},
		{
			name:     "whitespace output_text",
			response: `{"output_text":"   \n  "}`,
			wantErr:  true,
		},
		{
			name:     "empty output array",
			response: `{"output_text":null,"output":[]}`,
			wantErr:  true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.response)
			}))
			defer srv.Close()
			p := xai.New(xai.Config{
				APIKeys: []string{"x-key"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			answer, err := p.Synthesize(context.Background(), "q", []provider.Citation{
				{Title: "T", URL: "https://a.test"},
			})
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "empty synthesis") {
					t.Fatalf("Synthesize() error = %v, want empty synthesis error", err)
				}
				if answer != "" {
					t.Fatalf("Synthesize() answer = %q on error, want empty", answer)
				}
				return
			}
			if err != nil {
				t.Fatalf("Synthesize() error = %v", err)
			}
			if answer != tc.want {
				t.Fatalf("Synthesize() answer = %q, want %q", answer, tc.want)
			}
		})
	}
}

func TestSynthesizeCapsSourcesAt20(t *testing.T) {
	t.Parallel()
	var prompt string
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		var body responsesRequestBody
		if err := json.Unmarshal(data, &body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		if len(body.Input) == 1 {
			prompt = body.Input[0].Content
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"output_text":"ok"}`)
	}))
	defer srv.Close()

	citations := make([]provider.Citation, 21)
	for i := range citations {
		citations[i] = provider.Citation{
			Title: fmt.Sprintf("Source%d", i+1),
			URL:   fmt.Sprintf("https://s%d.test", i+1),
		}
	}
	p := xai.New(xai.Config{
		APIKeys: []string{"x-key"},
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	if _, err := p.Synthesize(context.Background(), "q", citations); err != nil {
		t.Fatalf("Synthesize() error = %v", err)
	}
	<-done
	if !strings.Contains(prompt, "[20] Source20 — https://s20.test") {
		t.Fatalf("prompt missing 20th source:\n%s", prompt)
	}
	if strings.Contains(prompt, "Source21") || strings.Contains(prompt, "[21]") {
		t.Fatalf("prompt included source beyond cap:\n%s", prompt)
	}
}

func TestSynthesizeFailoverAndBreaker(t *testing.T) {
	t.Parallel()

	t.Run("429 fails over to second key", func(t *testing.T) {
		t.Parallel()
		var (
			mu    sync.Mutex
			auths []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			auths = append(auths, r.Header.Get("Authorization"))
			n := len(auths)
			mu.Unlock()
			if n == 1 {
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, "rate limited")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"output_text":"ok"}`)
		}))
		defer srv.Close()

		p := xai.New(xai.Config{
			APIKeys: []string{"x-first", "x-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		answer, err := p.Synthesize(context.Background(), "q", []provider.Citation{{Title: "T", URL: "https://a.test"}})
		if err != nil {
			t.Fatalf("Synthesize() error = %v", err)
		}
		if answer != "ok" {
			t.Fatalf("Synthesize() answer = %q, want ok", answer)
		}
		mu.Lock()
		gotAuths := append([]string(nil), auths...)
		mu.Unlock()
		want := []string{"Bearer x-first", "Bearer x-second"}
		if !reflect.DeepEqual(gotAuths, want) {
			t.Fatalf("Authorization sequence = %v, want %v", gotAuths, want)
		}
		if got := p.AvailableKeys(); got != 1 {
			t.Fatalf("AvailableKeys() = %d, want 1 after 429 cooling", got)
		}
	})

	t.Run("five upstream failures open breaker", func(t *testing.T) {
		t.Parallel()
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "boom")
		}))
		defer srv.Close()

		breaker := health.NewCircuitBreaker()
		p := xai.New(xai.Config{
			APIKeys: []string{"k1", "k2", "k3", "k4", "k5"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
			Breaker: breaker,
		})
		citations := []provider.Citation{{Title: "T", URL: "https://a.test"}}
		// Each call tries up to three keys: 3 failures then 2 more = threshold 5.
		for call := range 2 {
			_, err := p.Synthesize(context.Background(), "q", citations)
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) || httpErr.Status != http.StatusInternalServerError {
				t.Fatalf("call %d error = %v, want HTTPError 500", call, err)
			}
		}
		if breaker.State() != "open" {
			t.Fatalf("breaker.State() = %q, want open after 5 failures", breaker.State())
		}
		if got := requests.Load(); got != 5 {
			t.Fatalf("server requests = %d, want 5", got)
		}
		_, err := p.Synthesize(context.Background(), "q", citations)
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Status != http.StatusServiceUnavailable || !httpErr.Retryable ||
			!strings.Contains(httpErr.Body, "circuit open") || httpErr.RetryAfter <= 0 {
			t.Fatalf("HTTPError = %+v, want retryable 503 circuit open", *httpErr)
		}
		if got := requests.Load(); got != 5 {
			t.Fatalf("server requests after circuit open = %d, want 5", got)
		}
	})
}

func TestForbiddenTerminalNoKeyRotation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		call func(*xai.Provider) error
	}{
		{
			name: "search",
			call: func(p *xai.Provider) error {
				_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
				return err
			},
		},
		{
			name: "synthesize",
			call: func(p *xai.Provider) error {
				_, err := p.Synthesize(context.Background(), "q", []provider.Citation{{Title: "T", URL: "https://a.test"}})
				return err
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				mu       sync.Mutex
				auths    []string
				requests int
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				auths = append(auths, r.Header.Get("Authorization"))
				requests++
				mu.Unlock()
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, "forbidden")
			}))
			defer srv.Close()

			p := xai.New(xai.Config{
				APIKeys: []string{"x-first", "x-second"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			err := tc.call(p)
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Provider != "xai" || httpErr.Status != http.StatusForbidden || httpErr.Retryable {
				t.Fatalf("HTTPError = %+v, want non-retryable xai 403", *httpErr)
			}
			mu.Lock()
			gotAuths := append([]string(nil), auths...)
			gotRequests := requests
			mu.Unlock()
			if gotRequests != 1 || !reflect.DeepEqual(gotAuths, []string{"Bearer x-first"}) {
				t.Fatalf("requests = %d auths = %v, want single request with first key", gotRequests, gotAuths)
			}
			if got := p.AvailableKeys(); got != 2 {
				t.Fatalf("AvailableKeys() = %d, want 2 (403 must not penalize keys)", got)
			}
		})
	}
}

func TestSearch400InvalidKeyFailover(t *testing.T) {
	t.Parallel()

	t.Run("invalid API key rotates to second key", func(t *testing.T) {
		t.Parallel()
		var (
			mu    sync.Mutex
			auths []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			auths = append(auths, r.Header.Get("Authorization"))
			n := len(auths)
			mu.Unlock()
			if n == 1 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"Incorrect API key provided"}}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"output_text":"ok"}`)
		}))
		defer srv.Close()

		p := xai.New(xai.Config{
			APIKeys: []string{"x-first", "x-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if out.Answer != "ok" {
			t.Fatalf("Answer = %q, want ok", out.Answer)
		}
		mu.Lock()
		gotAuths := append([]string(nil), auths...)
		mu.Unlock()
		want := []string{"Bearer x-first", "Bearer x-second"}
		if !reflect.DeepEqual(gotAuths, want) {
			t.Fatalf("Authorization sequence = %v, want %v", gotAuths, want)
		}
		if got := p.AvailableKeys(); got != 1 {
			t.Fatalf("AvailableKeys() = %d, want 1 after invalid-key failure", got)
		}
	})

	t.Run("unrelated 400 is terminal without key penalty", func(t *testing.T) {
		t.Parallel()
		var (
			mu    sync.Mutex
			auths []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			auths = append(auths, r.Header.Get("Authorization"))
			mu.Unlock()
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"model not found"}}`)
		}))
		defer srv.Close()

		p := xai.New(xai.Config{
			APIKeys: []string{"x-first", "x-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "xai" || httpErr.Status != http.StatusBadRequest || httpErr.Retryable {
			t.Fatalf("HTTPError = %+v, want non-retryable xai 400", *httpErr)
		}
		if httpErr.Body != `{"error":{"message":"model not found"}}` {
			t.Fatalf("HTTPError.Body = %q, want upstream body", httpErr.Body)
		}
		mu.Lock()
		gotAuths := append([]string(nil), auths...)
		mu.Unlock()
		if !reflect.DeepEqual(gotAuths, []string{"Bearer x-first"}) {
			t.Fatalf("Authorization sequence = %v, want only first key", gotAuths)
		}
		if got := p.AvailableKeys(); got != 2 {
			t.Fatalf("AvailableKeys() = %d, want 2 for unrelated 400", got)
		}
	})
}

func TestSynthesize400InvalidKeyFailover(t *testing.T) {
	t.Parallel()
	var (
		mu    sync.Mutex
		auths []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auths = append(auths, r.Header.Get("Authorization"))
		n := len(auths)
		mu.Unlock()
		if n == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"incorrect API key"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"output_text":"ok"}`)
	}))
	defer srv.Close()

	p := xai.New(xai.Config{
		APIKeys: []string{"x-first", "x-second"},
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	answer, err := p.Synthesize(context.Background(), "q", []provider.Citation{{Title: "T", URL: "https://a.test"}})
	if err != nil {
		t.Fatalf("Synthesize() error = %v", err)
	}
	if answer != "ok" {
		t.Fatalf("Synthesize() answer = %q, want ok", answer)
	}
	mu.Lock()
	gotAuths := append([]string(nil), auths...)
	mu.Unlock()
	want := []string{"Bearer x-first", "Bearer x-second"}
	if !reflect.DeepEqual(gotAuths, want) {
		t.Fatalf("Authorization sequence = %v, want %v", gotAuths, want)
	}
	if got := p.AvailableKeys(); got != 1 {
		t.Fatalf("AvailableKeys() = %d, want 1 after invalid-key failure", got)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestProviderDefaults(t *testing.T) {
	t.Parallel()
	if xai.DefaultBaseURL != "https://api.grok.com/v1" {
		t.Fatalf("DefaultBaseURL = %q, want https://api.grok.com/v1", xai.DefaultBaseURL)
	}
	if xai.DefaultModel != "grok-4.7" {
		t.Fatalf("DefaultModel = %q, want grok-4.7", xai.DefaultModel)
	}
	var (
		gotURL  string
		gotBody responsesRequestBody
	)
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotURL = req.URL.String()
		data, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &gotBody); err != nil {
			return nil, err
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"output_text":"ok"}`)),
			Request:    req,
		}, nil
	})}
	p := xai.New(xai.Config{
		APIKeys: []string{"x-key"},
		Client:  client,
	})
	if _, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"}); err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if gotURL != "https://api.grok.com/v1/responses" {
		t.Fatalf("request URL = %q, want https://api.grok.com/v1/responses", gotURL)
	}
	if gotBody.Model != "grok-4.7" {
		t.Fatalf("model = %q, want grok-4.7", gotBody.Model)
	}
}
