// Package mcp exposes Trellis search, extraction, research, and health tools
// over the Model Context Protocol.
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	sdkjsonrpc "github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jveko/trellis/internal/extract"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/reqid"
	"github.com/jveko/trellis/internal/research"
	"github.com/jveko/trellis/internal/search"
	"github.com/jveko/trellis/internal/telemetry"
	"github.com/jveko/trellis/internal/tokenauth"
)

// Searcher is the search aggregator contract consumed by the MCP server.
type Searcher interface {
	Search(ctx context.Context, req search.Request) (*search.Response, error)
}

// Extractor is the URL extractor contract consumed by the MCP server.
type Extractor interface {
	Extract(ctx context.Context, req extract.Request) (*extract.Response, error)
}

// Researcher is the research aggregator contract consumed by the MCP server.
type Researcher interface {
	Research(ctx context.Context, req research.Request) (*research.Response, error)
}

// Mapper is the URL discovery contract consumed by the MCP server.
type Mapper interface {
	Map(ctx context.Context, req extract.MapRequest) (*extract.MapResponse, error)
}

// HealthFunc returns the current provider health statuses.
type HealthFunc func(context.Context) []provider.HealthStatus

// Options configures the MCP server.
type Options struct {
	Version    string
	Searcher   Searcher
	Extractor  Extractor
	Researcher Researcher
	Mapper     Mapper
	Health     HealthFunc
	Telemetry  *telemetry.Logger
	Logger     *slog.Logger
	Costs      map[string]float64
	// Configured reports whether a registered provider is configured in this
	// deployment. Nil treats every registry provider as configured.
	Configured func(string) bool
}

// HealthResult is the structured output of the trellis_health tool.
type HealthResult struct {
	Providers []provider.HealthStatus `json:"providers"`
	Healthy   bool                    `json:"healthy"`
}

type searchInput struct {
	Query          string              `json:"query" jsonschema:"Natural-language search query."`
	Mode           string              `json:"mode,omitempty" jsonschema:"Search mode; see enum."`
	Intent         string              `json:"intent,omitempty" jsonschema:"Query intent; see enum."`
	Strategy       string              `json:"strategy,omitempty" jsonschema:"Evidence strategy; auto resolves from mode and intent. See enum."`
	Provider       string              `json:"provider,omitempty" jsonschema:"Explicit provider override; omit or use auto for routing. A single explicit provider still falls back to the priority chain if it fails."`
	Providers      provider.StringList `json:"providers,omitempty" jsonschema:"Optional search provider allowlist subset (server priority order applies; list order ignored). Omit when using provider override or auto."`
	MaxResults     int                 `json:"max_results,omitempty" jsonschema:"Maximum results; higher values increase latency and provider cost."`
	IncludeDomains provider.StringList `json:"include_domains,omitempty" jsonschema:"Only include results and citations from these domains (array or single string, for example [\"go.dev\"])."`
	ExcludeDomains provider.StringList `json:"exclude_domains,omitempty" jsonschema:"Exclude results and citations from these domains (array or single string)."`
	FromDate       string              `json:"from_date,omitempty" jsonschema:"Lower date bound (YYYY-MM-DD)."`
	ToDate         string              `json:"to_date,omitempty" jsonschema:"Upper date bound (YYYY-MM-DD)."`
	TimeRange      string              `json:"time_range,omitempty" jsonschema:"Relative range; see enum."`
	Country        string              `json:"country,omitempty" jsonschema:"Country or location hint (ISO code or common name)."`
	ExactMatch     bool                `json:"exact_match,omitempty" jsonschema:"Prefer exact phrase match."`
	SearchDepth    string              `json:"search_depth,omitempty" jsonschema:"Provider search depth; see enum."`
	ForceFresh     bool                `json:"force_fresh,omitempty" jsonschema:"Bypass soft provider caches and the service cache."`
	IncludeContent bool                `json:"include_content,omitempty" jsonschema:"Return extracted page content when supported."`
	IncludeAnswer  *bool               `json:"include_answer,omitempty" jsonschema:"Request a synthesized answer when supported. Omit for the service default (enabled unless response_format=concise); concise always suppresses it."`
	ResponseFormat string              `json:"response_format,omitempty" jsonschema:"Response format; concise returns a shorter response and suppresses the answer."`
}

type extractURLInput struct {
	URL             string              `json:"url,omitempty" jsonschema:"A single http(s) URL to extract."`
	URLs            provider.StringList `json:"urls,omitempty" jsonschema:"Multiple http(s) URLs to extract (max 20; array or single string)."`
	Formats         provider.StringList `json:"formats,omitempty" jsonschema:"Output formats such as markdown, text, or json. Omitted formats default to [\"markdown\"], or [\"json\"] when schema or prompt is set; json format requires a schema-capable provider (currently Firecrawl)."`
	OnlyMainContent *bool               `json:"only_main_content,omitempty" jsonschema:"Extract only the main content (default true)."`
	MaxChars        int                 `json:"max_chars,omitempty" jsonschema:"Maximum characters per page (default 8000, max 200000)."`
	MaxTotalChars   int                 `json:"max_total_chars,omitempty" jsonschema:"Maximum total characters across all extracted pages (default server setting, 100000)."`
	Concise         bool                `json:"concise,omitempty" jsonschema:"Return concise extracted content (lowers default max_chars to 1200 when max_total_chars is unset)."`
	Provider        string              `json:"provider,omitempty" jsonschema:"Extractor override; omit or use auto for the fallback chain. Allowed values are the enum."`
	Providers       provider.StringList `json:"providers,omitempty" jsonschema:"Optional extractor allowlist subset (server priority order applies; list order ignored)."`
	ForceFresh      bool                `json:"force_fresh,omitempty" jsonschema:"Bypass extractor caches."`
	Schema          map[string]any      `json:"schema,omitempty" jsonschema:"Optional JSON Schema object for structured extraction; requires a schema-capable provider (currently Firecrawl)."`
	Prompt          string              `json:"prompt,omitempty" jsonschema:"Optional extraction prompt/instructions for structured extraction; requires a schema-capable provider (currently Firecrawl)."`
	ExtractionDepth string              `json:"extraction_depth,omitempty" jsonschema:"Extraction depth hint; see enum."`
}

type mapInput struct {
	URL               string              `json:"url" jsonschema:"http(s) URL of the site or sitemap to map (required)."`
	Query             string              `json:"query,omitempty" jsonschema:"Optional query to filter discovered URLs."`
	Provider          string              `json:"provider,omitempty" jsonschema:"Map provider override; omit or use auto for routing. Allowed values are the enum."`
	Providers         provider.StringList `json:"providers,omitempty" jsonschema:"Optional map provider allowlist subset (server priority order applies; list order ignored)."`
	MaxResults        int                 `json:"max_results,omitempty" jsonschema:"Maximum URLs to return (1-100, default 25)."`
	IncludeSubdomains bool                `json:"include_subdomains,omitempty" jsonschema:"Include URLs from subdomains (requires a capable provider such as Firecrawl)."`
	ForceFresh        bool                `json:"force_fresh,omitempty" jsonschema:"Bypass map caches."`
}

type researchInput struct {
	Query          string              `json:"query,omitempty" jsonschema:"Research question or topic (required for fresh research; optional with cursor)."`
	WebMaxResults  int                 `json:"web_max_results,omitempty" jsonschema:"Web results to gather; higher values increase latency and cost."`
	ScrapeTopN     int                 `json:"scrape_top_n,omitempty" jsonschema:"Top web results to scrape."`
	Mode           string              `json:"mode,omitempty" jsonschema:"Search mode; see enum."`
	Intent         string              `json:"intent,omitempty" jsonschema:"Query intent; see enum."`
	Strategy       string              `json:"strategy,omitempty" jsonschema:"Evidence strategy; auto/fast/deep clamp to balanced, verify adds corroboration counts and suppresses answers."`
	IncludeDomains provider.StringList `json:"include_domains,omitempty" jsonschema:"Only include results and citations from these domains (array or single string, for example [\"go.dev\"])."`
	ExcludeDomains provider.StringList `json:"exclude_domains,omitempty" jsonschema:"Exclude results and citations from these domains (array or single string)."`
	FromDate       string              `json:"from_date,omitempty" jsonschema:"Lower date bound (YYYY-MM-DD)."`
	ToDate         string              `json:"to_date,omitempty" jsonschema:"Upper date bound (YYYY-MM-DD)."`
	Cursor         string              `json:"cursor,omitempty" jsonschema:"Short opaque 32-character continuation cursor from pagination.cursor (valid 120s). Pass it verbatim with no edits; omit query or repeat the original query. On invalid_cursor or cursor_expired, start a new research call without a cursor."`
	PageSize       int                 `json:"page_size,omitempty" jsonschema:"Scraped pages per results page (1-10; defaults to the server setting; ignored on cursor continuations)."`
}

type healthInput struct{}

// NewServer builds the MCP server with search, extract_url, research, and
// trellis_health tools.
func NewServer(opts Options) *sdk.Server {
	firecrawlConfigured := providerConfigured(opts.Configured, "firecrawl")
	extractUsage := "Use extract_url to read full page content"
	if firecrawlConfigured {
		extractUsage += " (including JSON-schema structured extraction)"
	}
	instructions := "Use search to discover sources across providers (fast=1 provider, balanced=2-provider blend, verify=3-provider corroboration, deep=blend plus top-3 scrape, max=all configured providers + corroboration + top-5 scrape). " +
		extractUsage + " and trellis_map to discover URLs for a site; use research for multi-angle web investigations with citations. Cite result URLs. " +
		"Only use provider names published in each tool's schema for this deployment; call trellis_health to inspect configured providers and capabilities instead of trying unconfigured names. " +
		"Omit optional fields to use published defaults; pass research pagination.cursor verbatim."
	server := sdk.NewServer(
		&sdk.Implementation{
			Name:        "trellis",
			Title:       "Trellis",
			Description: "Multi-provider web search, extraction, and research for agents",
			Version:     opts.Version,
		},
		&sdk.ServerOptions{
			Instructions: instructions,
		},
	)

	sdk.AddTool(server, &sdk.Tool{
		Name: "search",
		Description: "Search the internet for information. Default tool for any internet-based query. " +
			"Resolution precedence: provider > mode > intent > automatic query analysis. " +
			"Strategies: fast (1 provider + snippets), balanced (2-provider RRF blend), verify (3-provider blend with corroboration counts, answer suppressed), deep (balanced blend + scrape top-3), max (all configured providers + corroboration + top-5 scrape; maximum quality). " +
			"For multi-angle investigations with citations, use the research tool instead. " +
			"Do not use search to read a known URL's full content — use extract_url instead; do not use search for synthesized multi-source investigations — use research instead. " +
			"Defaults: strategy=auto, max_results=5, response_format=auto. include_domains/exclude_domains filter results and citations; explicit selections skip automatic answer enrichment and may omit answers (a single explicit provider can still fall back to the priority chain if it fails). " +
			"On failure returns isError=true with structuredContent.error (code, message, hint, retryable, retry_after_seconds) and structuredContent.error.provider_errors.",
		InputSchema:  buildSearchInputSchema(opts.Configured),
		OutputSchema: buildSearchOutputSchema(),
		Annotations: &sdk.ToolAnnotations{
			Title:           "Web Search",
			ReadOnlyHint:    true,
			DestructiveHint: new(false),
			IdempotentHint:  false,
			OpenWorldHint:   new(true),
		},
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in searchInput) (*sdk.CallToolResult, search.Response, error) {
		resp, err := opts.Searcher.Search(ctx, search.Request{
			Query:          in.Query,
			Mode:           in.Mode,
			Intent:         in.Intent,
			Strategy:       in.Strategy,
			Provider:       in.Provider,
			Providers:      []string(in.Providers),
			MaxResults:     in.MaxResults,
			IncludeDomains: in.IncludeDomains,
			ExcludeDomains: in.ExcludeDomains,
			FromDate:       in.FromDate,
			ToDate:         in.ToDate,
			TimeRange:      in.TimeRange,
			Country:        in.Country,
			ExactMatch:     in.ExactMatch,
			SearchDepth:    in.SearchDepth,
			ForceFresh:     in.ForceFresh,
			IncludeContent: in.IncludeContent,
			IncludeAnswer:  in.IncludeAnswer,
			ResponseFormat: in.ResponseFormat,
		})
		if err != nil {
			return errorToolResult(err), search.Response{}, nil
		}
		if resp != nil && resp.Results == nil {
			cp := *resp
			cp.Results = []provider.SearchResult{}
			resp = &cp
		}
		return &sdk.CallToolResult{
			Content: []sdk.Content{&sdk.TextContent{Text: formatSearchMarkdown(resp, in.ResponseFormat)}},
		}, *resp, nil
	})

	extractDescription := "Extract clean readable content from one or more URLs using a fallback chain of hosted extractors first (Firecrawl, Parallel, You.com, Exa, Epochal, Tavily, Jina), with native HTML extraction as the last resort. " +
		"Supports prompt, extraction_depth, and schema for structured JSON extraction; schema, prompt, and json format require a schema-capable provider (currently Firecrawl). Returns markdown-style content, title, description, language, provider, optional json, truncation flag, warnings, and per-URL errors. " +
		"Provide one or more URLs with the url or urls argument; pass formats as an array via formats (for example [\"markdown\"]). " +
		"max_chars defaults to 8000; capped content sets results[].truncated and adds a content-truncated marker in Markdown. " +
		"To discover URLs for a site instead, use trellis_map. " +
		"Do not use extract_url to discover pages or answer questions across the web — use search instead; do not use extract_url for multi-source investigations — use research instead. " +
		"Per-URL failures include code, message, hint, retryable, retry_after_seconds, and attempts; all-URL failure returns isError=true with the same structured errors."
	if !firecrawlConfigured {
		extractDescription += " Structured extraction (schema, prompt, and json format) is currently unavailable until a schema-capable provider (Firecrawl) is configured."
	}
	sdk.AddTool(server, &sdk.Tool{
		Name:         "extract_url",
		Description:  extractDescription,
		InputSchema:  buildExtractInputSchema(opts.Configured),
		OutputSchema: buildExtractOutputSchema(),
		Annotations: &sdk.ToolAnnotations{
			Title:           "URL Content Extraction",
			ReadOnlyHint:    true,
			DestructiveHint: new(false),
			IdempotentHint:  true,
			OpenWorldHint:   new(true),
		},
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in extractURLInput) (*sdk.CallToolResult, extract.Response, error) {
		urls := make([]string, 0, len(in.URLs)+1)
		if in.URL != "" {
			urls = append(urls, in.URL)
		}
		urls = append(urls, in.URLs...)
		var schema json.RawMessage
		if in.Schema != nil {
			raw, marshalErr := json.Marshal(in.Schema)
			if marshalErr != nil {
				return errorToolResult(marshalErr), extract.Response{}, nil
			}
			schema = raw
		}
		resp, err := opts.Extractor.Extract(ctx, extract.Request{
			URLs:            urls,
			Provider:        in.Provider,
			Providers:       in.Providers,
			MaxChars:        in.MaxChars,
			MaxTotalChars:   in.MaxTotalChars,
			Concise:         in.Concise,
			Formats:         in.Formats,
			OnlyMainContent: in.OnlyMainContent,
			ForceFresh:      in.ForceFresh,
			Schema:          schema,
			Prompt:          in.Prompt,
			ExtractionDepth: in.ExtractionDepth,
		})
		if err != nil {
			return errorToolResult(err), extract.Response{}, nil
		}
		if resp != nil && resp.Results == nil {
			cp := *resp
			cp.Results = []provider.ExtractResult{}
			resp = &cp
		}
		result := &sdk.CallToolResult{
			Content: []sdk.Content{&sdk.TextContent{Text: formatExtractMarkdown(resp)}},
			IsError: len(resp.Results) == 0 && len(resp.Errors) > 0,
		}
		if result.IsError {
			result.StructuredContent = *resp
		}
		return result, *resp, nil
	})

	mapDescription := "Discover URLs for a site using a map-capable provider chain (Firecrawl, Tavily). " +
		"Returns the mapped site URL, the provider used, and discovered URLs with optional title and description. " +
		"max_results defaults to 25; include_subdomains requires a capable provider such as Firecrawl (Tavily handles the default host scope). " +
		"Do not use trellis_map to read page content — use extract_url instead; do not use trellis_map for web search — use search instead. " +
		"On failure returns isError=true with structuredContent.error (code, message, hint, retryable, retry_after_seconds, attempts, upstream_code, request_id, param, docs_url)."
	if !firecrawlConfigured {
		mapDescription += " include_subdomains and force_fresh are currently unavailable until Firecrawl is configured."
	}
	sdk.AddTool(server, &sdk.Tool{
		Name:         "trellis_map",
		Description:  mapDescription,
		InputSchema:  buildMapInputSchema(opts.Configured),
		OutputSchema: buildMapOutputSchema(),
		Annotations: &sdk.ToolAnnotations{
			Title:           "Site URL Map",
			ReadOnlyHint:    true,
			DestructiveHint: new(false),
			IdempotentHint:  false,
			OpenWorldHint:   new(true),
		},
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in mapInput) (*sdk.CallToolResult, extract.MapResponse, error) {
		if opts.Mapper == nil {
			return errorToolResult(&mapToolError{err: errMapNotConfigured}), extract.MapResponse{}, nil
		}
		resp, err := opts.Mapper.Map(ctx, extract.MapRequest{
			URL:               in.URL,
			Query:             in.Query,
			Provider:          in.Provider,
			Providers:         in.Providers,
			MaxResults:        in.MaxResults,
			IncludeSubdomains: in.IncludeSubdomains,
			ForceFresh:        in.ForceFresh,
		})
		if err != nil {
			return errorToolResult(&mapToolError{err: err}), extract.MapResponse{}, nil //nolint:nilerr // MCP tool errors are returned in the result payload.
		}
		if resp != nil && resp.Results == nil {
			cp := *resp
			cp.Results = []provider.MapResult{}
			resp = &cp
		}
		return &sdk.CallToolResult{
			Content: []sdk.Content{&sdk.TextContent{Text: formatMapMarkdown(resp)}},
		}, *resp, nil
	})

	sdk.AddTool(server, &sdk.Tool{
		Name: "research",
		Description: "Deep multi-source investigation: web search + top-page scraping. " +
			"Synthesis is unavailable; responses include web sources, citations, providers consulted, provider errors, and per-page metadata (provider, truncation, warnings, and typed scrape errors). " +
			"Defaults: web_max_results=5, scrape_top_n=1. " +
			"Strategy auto/fast/deep clamp to balanced; verify adds corroboration counts and suppresses answers. " +
			"Do not use research for quick single-fact lookups — use search instead; do not use research to read one known URL — use extract_url instead. " +
			"Pass pagination.cursor verbatim from a previous research response to fetch more scraped pages (short opaque token, valid 120s; continuation omits the answer). " +
			"On failure returns isError=true with structuredContent.error (code, message, hint, retryable, retry_after_seconds); scraped_pages include typed error_code/error_hint when scraping fails.",
		InputSchema:  buildResearchInputSchema(),
		OutputSchema: buildResearchOutputSchema(),
		Annotations: &sdk.ToolAnnotations{
			Title:           "Deep Research",
			ReadOnlyHint:    true,
			DestructiveHint: new(false),
			IdempotentHint:  false,
			OpenWorldHint:   new(true),
		},
	}, func(ctx context.Context, req *sdk.CallToolRequest, in researchInput) (*sdk.CallToolResult, research.Response, error) {
		var onProgress func(research.Progress)
		if req != nil && req.Params != nil && req.Session != nil {
			if token := req.Params.GetProgressToken(); token != nil {
				session := req.Session
				onProgress = func(p research.Progress) {
					if progressErr := session.NotifyProgress(ctx, &sdk.ProgressNotificationParams{
						ProgressToken: token,
						Progress:      float64(p.Step),
						Total:         float64(p.Total),
						Message:       p.Message,
					}); progressErr != nil && opts.Logger != nil {
						opts.Logger.Debug("notify MCP progress failed", "error", progressErr, "request_id", reqid.FromContext(ctx))
					}
				}
			}
		}
		resp, err := opts.Researcher.Research(ctx, research.Request{
			Query:          in.Query,
			WebMaxResults:  in.WebMaxResults,
			ScrapeTopN:     in.ScrapeTopN,
			Mode:           in.Mode,
			Intent:         in.Intent,
			Strategy:       in.Strategy,
			IncludeDomains: in.IncludeDomains,
			ExcludeDomains: in.ExcludeDomains,
			FromDate:       in.FromDate,
			ToDate:         in.ToDate,
			Cursor:         in.Cursor,
			PageSize:       in.PageSize,
			OnProgress:     onProgress,
		})
		if err != nil {
			return errorToolResult(err), research.Response{}, nil
		}
		if resp != nil && resp.WebResults == nil {
			cp := *resp
			cp.WebResults = []provider.SearchResult{}
			resp = &cp
		}
		return &sdk.CallToolResult{
			Content: []sdk.Content{&sdk.TextContent{Text: formatResearchMarkdown(resp)}},
		}, *resp, nil
	})

	sdk.AddTool(server, &sdk.Tool{
		Name: "trellis_health",
		Description: "Check Trellis server health and provider status for search, extraction, map, and research providers. Use only when encountering errors. " +
			"Do not use trellis_health as a routine status check — use search for normal queries; use trellis_health only to diagnose provider or configuration failures.",
		InputSchema:  schemaFor[healthInput](),
		OutputSchema: buildHealthOutputSchema(),
		Annotations: &sdk.ToolAnnotations{
			Title:           "Health Check",
			ReadOnlyHint:    true,
			DestructiveHint: new(false),
			IdempotentHint:  true,
			OpenWorldHint:   new(false),
		},
	}, func(ctx context.Context, _ *sdk.CallToolRequest, _ healthInput) (*sdk.CallToolResult, HealthResult, error) {
		var statuses []provider.HealthStatus
		if opts.Health != nil {
			statuses = opts.Health(ctx)
		}
		if statuses == nil {
			statuses = []provider.HealthStatus{}
		}
		result := HealthResult{Providers: statuses, Healthy: provider.HealthyStatuses(statuses)}
		return &sdk.CallToolResult{
			Content: []sdk.Content{&sdk.TextContent{Text: formatHealthMarkdown(result)}},
		}, result, nil
	})

	server.AddReceivingMiddleware(panicRecoveryMiddleware(opts.Logger))
	server.AddReceivingMiddleware(schemaValidationMiddleware())
	if opts.Telemetry != nil || opts.Logger != nil {
		server.AddReceivingMiddleware(telemetryMiddleware(opts.Telemetry, opts.Logger, opts.Costs))
	}

	return server
}

// schemaValidationMiddleware converts SDK JSON-schema argument validation
// failures into the documented typed tool error so clients can classify
// schema and handler validation failures consistently.
func schemaValidationMiddleware() sdk.Middleware {
	return func(next sdk.MethodHandler) sdk.MethodHandler {
		return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
			res, err := next(ctx, method, req)
			if method != telemetryMethodToolsCall || err != nil {
				return res, err
			}
			result, ok := res.(*sdk.CallToolResult)
			if !ok || result == nil || !result.IsError || result.StructuredContent != nil {
				return res, nil
			}
			raw := callToolResultErrorText(result)
			const prefix = `validating "arguments":`
			if !strings.HasPrefix(raw, prefix) {
				return res, nil
			}
			detail := strings.TrimSpace(strings.TrimPrefix(raw, prefix))
			detail = strings.TrimSpace(strings.TrimPrefix(detail, "validating root:"))
			te := ToolError{
				Code:    "invalid_request",
				Message: schemaValidationMessage(detail),
				Hint:    "call tools/list for the input schema; check required fields, allowed values, and extra properties",
				Param:   schemaValidationParam(detail),
			}
			fixed := &sdk.CallToolResult{
				IsError:           true,
				Content:           []sdk.Content{&sdk.TextContent{Text: toolErrorMessage(te)}},
				StructuredContent: toolErrorPayload{Error: te},
			}
			if cause := result.GetError(); cause != nil {
				fixed.SetError(cause)
			} else {
				fixed.SetError(errors.New(te.Message))
			}
			return fixed, nil
		}
	}
}

const maxSchemaValidationMessageLen = 200

type schemaValidationLeaf struct {
	path    string
	message string
}

func schemaValidationMessage(detail string) string {
	detail = strings.TrimSpace(detail)
	for strings.HasPrefix(detail, "validating root:") {
		detail = strings.TrimSpace(strings.TrimPrefix(detail, "validating root:"))
	}
	leaves := schemaValidationLeaves(detail)
	if len(leaves) == 0 {
		return "invalid arguments"
	}
	allMissing := true
	missingGroups := make([][]string, 0, len(leaves))
	for _, leaf := range leaves {
		fields := schemaValidationMissingFields(leaf.message)
		if len(fields) == 0 {
			allMissing = false
			break
		}
		missingGroups = append(missingGroups, fields)
	}
	if allMissing {
		if len(missingGroups) == 1 {
			fields := missingGroups[0]
			if len(fields) == 1 {
				return fmt.Sprintf("missing required field %q", fields[0])
			}
			quoted := make([]string, len(fields))
			for i, field := range fields {
				quoted[i] = fmt.Sprintf("%q", field)
			}
			return "missing required fields " + strings.Join(quoted, ", ")
		}
		parts := make([]string, 0, len(missingGroups))
		seen := make(map[string]struct{}, len(missingGroups))
		for _, group := range missingGroups {
			for _, field := range group {
				quoted := fmt.Sprintf("%q", field)
				if _, ok := seen[quoted]; ok {
					continue
				}
				seen[quoted] = struct{}{}
				parts = append(parts, quoted)
			}
		}
		if len(parts) > 0 {
			return "missing required field " + strings.Join(parts, " or ")
		}
	}
	chosen := leaves[0]
	for _, leaf := range leaves {
		if !strings.HasPrefix(leaf.message, "type:") {
			chosen = leaf
			break
		}
	}
	field := schemaValidationField(chosen.path)
	if field == "" {
		field = schemaValidationParam(detail)
	}
	return schemaValidationLeafMessage(field, chosen.message)
}

func schemaValidationLeaves(detail string) []schemaValidationLeaf {
	lines := strings.Split(detail, "\n")
	leaves := make([]schemaValidationLeaf, 0, len(lines))
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		path := ""
		for strings.HasPrefix(line, "validating ") {
			rest := strings.TrimPrefix(line, "validating ")
			colon := strings.Index(rest, ": ")
			if colon < 0 {
				break
			}
			path = strings.TrimSpace(rest[:colon])
			line = strings.TrimSpace(rest[colon+2:])
		}
		if line == "" || strings.HasSuffix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "anyOf: did not validate") ||
			strings.HasPrefix(line, "oneOf: did not validate") ||
			strings.HasPrefix(line, "allOf:") {
			continue
		}
		leaves = append(leaves, schemaValidationLeaf{path: path, message: line})
	}
	return leaves
}

func schemaValidationMissingFields(message string) []string {
	const prefix = "required: missing properties:"
	if !strings.HasPrefix(message, prefix) {
		return nil
	}
	return quotedStrings(strings.TrimPrefix(message, prefix))
}

func quotedStrings(s string) []string {
	var out []string
	for {
		start := strings.IndexByte(s, '"')
		if start < 0 {
			return out
		}
		s = s[start:]
		end := -1
		escaped := false
		for i := 1; i < len(s); i++ {
			switch {
			case escaped:
				escaped = false
			case s[i] == '\\':
				escaped = true
			case s[i] == '"':
				end = i
			}
			if end >= 0 {
				break
			}
		}
		if end < 0 {
			return out
		}
		raw := s[:end+1]
		if value, err := strconv.Unquote(raw); err == nil {
			out = append(out, value)
		} else {
			out = append(out, raw[1:end])
		}
		s = s[end+1:]
	}
}

func schemaValidationField(path string) string {
	if i := strings.Index(path, "/properties/"); i >= 0 {
		rest := path[i+len("/properties/"):]
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			rest = rest[:slash]
		}
		rest = strings.ReplaceAll(strings.ReplaceAll(rest, "~1", "/"), "~0", "~")
		return rest
	}
	return ""
}

func schemaValidationLeafMessage(field, message string) string {
	subject := field
	if subject == "" {
		subject = "value"
	}
	switch {
	case strings.HasPrefix(message, "enum: "):
		rest := strings.TrimPrefix(message, "enum: ")
		const marker = " does not equal any of: "
		if i := strings.Index(rest, marker); i >= 0 {
			value := rest[:i]
			allowedRaw := strings.TrimSpace(rest[i+len(marker):])
			allowedRaw = strings.TrimSuffix(strings.TrimPrefix(allowedRaw, "["), "]")
			allowed := strings.Fields(allowedRaw)
			msg := fmt.Sprintf("%s has unsupported value %q", subject, value)
			if len(allowed) > 0 {
				msg += "; allowed: " + strings.Join(allowed, ", ")
			}
			return msg
		}
	case strings.HasPrefix(message, "minimum: "):
		if limit := schemaValidationBoundLimit(message, " is less than "); limit != "" {
			return fmt.Sprintf("%s must be at least %s", subject, limit)
		}
	case strings.HasPrefix(message, "maximum: "):
		if limit := schemaValidationBoundLimit(message, " is greater than "); limit != "" {
			return fmt.Sprintf("%s must be at most %s", subject, limit)
		}
	case strings.HasPrefix(message, "pattern: "):
		if strings.Contains(message, datePattern) {
			return fmt.Sprintf("%s must use YYYY-MM-DD format", subject)
		}
		return fmt.Sprintf("%s has an invalid format", subject)
	case strings.HasPrefix(message, "maxItems: "):
		if limit := schemaValidationBoundLimit(message, " is greater than "); limit != "" {
			return fmt.Sprintf("%s must have at most %s items", subject, limit)
		}
	case strings.HasPrefix(message, "minItems: "):
		if limit := schemaValidationBoundLimit(message, " is less than "); limit != "" {
			return fmt.Sprintf("%s must have at least %s items", subject, limit)
		}
	case strings.HasPrefix(message, "minLength: "):
		if limit := schemaValidationBoundLimit(message, " fewer than "); limit != "" {
			if limit == "1" {
				return fmt.Sprintf("%s must not be empty", subject)
			}
			return fmt.Sprintf("%s must be at least %s characters", subject, limit)
		}
	case strings.HasPrefix(message, "maxLength: "):
		if limit := schemaValidationBoundLimit(message, " more than "); limit != "" {
			return fmt.Sprintf("%s must be at most %s characters", subject, limit)
		}
	case strings.HasPrefix(message, "type: "):
		if i := strings.Index(message, ", want "); i >= 0 {
			want := strings.TrimSpace(message[i+len(", want "):])
			return fmt.Sprintf("%s must be of type %s", subject, want)
		}
	}
	return schemaValidationSanitize(message)
}

func schemaValidationBoundLimit(message, marker string) string {
	i := strings.Index(message, marker)
	if i < 0 {
		return ""
	}
	raw := strings.TrimSpace(message[i+len(marker):])
	if f, err := strconv.ParseFloat(raw, 64); err == nil {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	return raw
}

func schemaValidationSanitize(message string) string {
	message = strings.ReplaceAll(message, "\n", " ")
	message = strings.Join(strings.Fields(message), " ")
	for strings.HasPrefix(message, "validating ") {
		colon := strings.Index(message, ": ")
		if colon < 0 {
			break
		}
		message = strings.TrimSpace(message[colon+2:])
	}
	if message == "" {
		return "invalid arguments"
	}
	runes := []rune(message)
	if len(runes) > maxSchemaValidationMessageLen {
		message = string(runes[:maxSchemaValidationMessageLen-3]) + "..."
	}
	return message
}

func schemaValidationParam(detail string) string {
	const propsPrefix = "/properties/"
	if i := strings.Index(detail, propsPrefix); i >= 0 {
		rest := detail[i+len(propsPrefix):]
		for j, r := range rest {
			if r == '/' || r == ':' || r == ' ' || r == '\n' || r == ',' || r == ']' {
				rest = rest[:j]
				break
			}
		}
		rest = strings.ReplaceAll(strings.ReplaceAll(rest, "~1", "/"), "~0", "~")
		if rest != "" {
			return rest
		}
	}
	if i := strings.Index(detail, "missing properties:"); i >= 0 {
		if fields := quotedStrings(detail[i+len("missing properties:"):]); len(fields) > 0 {
			return fields[0]
		}
	}
	return ""
}

func panicRecoveryMiddleware(logger *slog.Logger) sdk.Middleware {
	return func(next sdk.MethodHandler) sdk.MethodHandler {
		return func(ctx context.Context, method string, req sdk.Request) (res sdk.Result, err error) {
			defer func() {
				if rec := recover(); rec != nil {
					if logger != nil {
						attrs := []any{"method", method, "panic", rec, "stack", string(debug.Stack())}
						if rid := reqid.FromContext(ctx); rid != "" {
							attrs = append(attrs, "request_id", rid)
						}
						logger.Error("panic in MCP handler", attrs...)
					}
					panicErr := fmt.Errorf("panic in MCP %s handler: %v", method, rec)
					if method == telemetryMethodToolsCall {
						res, err = internalErrorToolResult(panicErr), nil
						return
					}
					res, err = nil, panicErr
				}
			}()
			return next(ctx, method, req)
		}
	}
}

func isTimeoutError(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || strings.Contains(strings.ToLower(err.Error()), "timed out")
}

const telemetryMethodToolsCall = "tools/call"

// classifyTelemetryProtocolError maps JSON-RPC protocol errors (for example an
// unknown tool) to the same client-error status and error code used for typed
// tool errors instead of recording them as internal server failures.
func classifyTelemetryProtocolError(err error) (status int, code, text string) {
	if err == nil {
		return http.StatusOK, "", ""
	}
	var rpcErr *sdkjsonrpc.Error
	if errors.As(err, &rpcErr) {
		message := rpcErr.Message
		if message == "" {
			message = err.Error()
		}
		switch rpcErr.Code {
		case sdkjsonrpc.CodeInvalidParams, sdkjsonrpc.CodeInvalidRequest, sdkjsonrpc.CodeMethodNotFound:
			return http.StatusBadRequest, "invalid_request", telemetry.TruncateMessage(message, telemetry.MaxErrorMessageRunes)
		default:
			return http.StatusInternalServerError, "internal_error", telemetry.TruncateMessage(message, telemetry.MaxErrorMessageRunes)
		}
	}
	if strings.Contains(strings.ToLower(err.Error()), "unknown tool") {
		return http.StatusBadRequest, "invalid_request", telemetry.TruncateMessage(err.Error(), telemetry.MaxErrorMessageRunes)
	}
	return http.StatusInternalServerError, "internal_error", telemetry.TruncateMessage(err.Error(), telemetry.MaxErrorMessageRunes)
}

func toolErrorHTTPStatus(code string, hasStructured bool) int {
	if code == "" {
		if !hasStructured {
			// Schema validation failures are produced by the SDK without a
			// structured tool error payload.
			return 400
		}
		return 500
	}
	switch code {
	case "provider_error":
		return 502
	case "no_providers", "synthesis_unavailable", "unavailable":
		return 503
	case "timeout", "canceled":
		return 504
	case "cursor_expired":
		return 410
	case "rate_limited", "quota_exceeded":
		return 429
	case "invalid_request", "invalid_cursor", "validation", "not_found":
		return 400
	default:
		return 500
	}
}

func telemetryMiddleware(tel *telemetry.Logger, logger *slog.Logger, costs map[string]float64) sdk.Middleware {
	return func(next sdk.MethodHandler) sdk.MethodHandler {
		return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
			if method != telemetryMethodToolsCall {
				return next(ctx, method, req)
			}
			start := time.Now()
			res, err := next(ctx, method, req)
			latencyMS := float64(time.Since(start)) / float64(time.Millisecond)

			tool := ""
			if req != nil && sdk.HasParams(req) {
				switch params := req.GetParams().(type) {
				case *sdk.CallToolParamsRaw:
					if params != nil {
						tool = params.Name
					}
				case *sdk.CallToolParams:
					if params != nil {
						tool = params.Name
					}
				}
			}

			status := 200
			providerUsed := ""
			errText := ""
			errorCode := ""
			providerErrorDetails := ""
			var retryAfter, providerErrors int
			rateLimitedHint := false
			resultIsError := false
			if err != nil {
				status, errorCode, errText = classifyTelemetryProtocolError(err)
			} else if result, ok := res.(*sdk.CallToolResult); ok && result != nil {
				providerUsed = providerUsedFromStructured(result.StructuredContent)
				if result.IsError {
					resultIsError = true
					errText = telemetry.TruncateMessage(callToolResultErrorText(result), telemetry.MaxErrorMessageRunes)
					meta := errorMetadataFromStructured(result.StructuredContent)
					errorCode = meta.Code
					retryAfter = meta.RetryAfterSeconds
					providerErrors = meta.ProviderErrors
					providerErrorDetails = meta.ProviderErrorDetails
					rateLimitedHint = meta.RateLimitedHint
					status = toolErrorHTTPStatus(errorCode, result.StructuredContent != nil)
				} else {
					providerErrors, providerErrorDetails = partialProviderFailuresFromStructured(result.StructuredContent)
				}
			}
			rateLimited := errorCode == "rate_limited" || errorCode == "quota_exceeded" || rateLimitedHint

			requestID := reqid.FromContext(ctx)
			tokenID := tokenauth.TokenIDFromContext(ctx)
			if tel != nil {
				tel.Enqueue(telemetry.Event{
					Timestamp:            time.Now(),
					RequestID:            requestID,
					TokenID:              tokenID,
					Method:               "MCP",
					Path:                 "/mcp",
					Tool:                 tool,
					ProviderUsed:         providerUsed,
					Status:               status,
					LatencyMS:            latencyMS,
					Error:                errText,
					ErrorCode:            errorCode,
					RateLimited:          rateLimited,
					RetryAfterSeconds:    retryAfter,
					ProviderErrors:       providerErrors,
					ProviderErrorDetails: providerErrorDetails,
					CostUSD:              telemetry.EstimateCost(providerUsed, costs),
				})
			}

			if logger != nil && (err != nil || status >= 400 || resultIsError || providerErrors > 0) {
				msg := "MCP tool completed with provider errors"
				if err != nil || status >= 400 || resultIsError {
					msg = "MCP tool failed"
				}
				level := slog.LevelWarn
				if err != nil || status >= 500 {
					level = slog.LevelError
				}
				attrs := []any{"tool", tool, "request_id", requestID}
				if tokenID > 0 {
					attrs = append(attrs, "token_id", tokenID)
				}
				attrs = append(attrs, "status", status, "latency_ms", latencyMS)
				if errorCode != "" {
					attrs = append(attrs, "error_code", errorCode)
				}
				if errText != "" {
					attrs = append(attrs, "error", errText)
				}
				if providerUsed != "" {
					attrs = append(attrs, "provider_used", providerUsed)
				}
				if providerErrors > 0 {
					attrs = append(attrs, "provider_errors", providerErrors)
				}
				if providerErrorDetails != "" {
					attrs = append(attrs, "provider_error_details", providerErrorDetails)
				}
				logger.Log(ctx, level, msg, attrs...)
			}
			return res, err
		}
	}
}

type telemetryFailureProbe struct {
	Provider          string                  `json:"provider"`
	Code              string                  `json:"code"`
	ErrorCode         string                  `json:"error_code"`
	StatusCode        int                     `json:"status_code"`
	RetryAfterSeconds int                     `json:"retry_after_seconds"`
	Error             string                  `json:"error"`
	Attempts          []telemetryFailureProbe `json:"attempts"`
}

func (p telemetryFailureProbe) failureCode() string {
	if p.Code != "" {
		return p.Code
	}
	return p.ErrorCode
}

func (p telemetryFailureProbe) failure() telemetry.ProviderFailure {
	return telemetry.ProviderFailure{
		Provider:          p.Provider,
		Code:              p.failureCode(),
		StatusCode:        p.StatusCode,
		RetryAfterSeconds: p.RetryAfterSeconds,
	}
}

func (p telemetryFailureProbe) isFailure() bool {
	return p.Error != "" || p.Code != "" || p.ErrorCode != ""
}

type telemetryToolErrorProbe struct {
	Code              string                  `json:"code"`
	RetryAfterSeconds int                     `json:"retry_after_seconds"`
	ProviderErrors    []telemetryFailureProbe `json:"provider_errors"`
	Attempts          []telemetryFailureProbe `json:"attempts"`
}

type telemetryStructuredErrorProbe struct {
	Error          *telemetryToolErrorProbe `json:"error"`
	Errors         []telemetryFailureProbe  `json:"errors"`
	ProviderErrors []telemetryFailureProbe  `json:"provider_errors"`
	ScrapedPages   []telemetryFailureProbe  `json:"scraped_pages"`
}

type telemetryErrorMetadata struct {
	Code                 string
	RetryAfterSeconds    int
	ProviderErrors       int
	ProviderErrorDetails string
	RateLimitedHint      bool
}

func probeStructuredError(structured any) (telemetryStructuredErrorProbe, bool) {
	if structured == nil {
		return telemetryStructuredErrorProbe{}, false
	}
	raw, err := json.Marshal(structured)
	if err != nil {
		return telemetryStructuredErrorProbe{}, false
	}
	var probe telemetryStructuredErrorProbe
	if err := json.Unmarshal(raw, &probe); err != nil {
		return telemetryStructuredErrorProbe{}, false
	}
	return probe, true
}

func errorMetadataFromStructured(structured any) telemetryErrorMetadata {
	probe, ok := probeStructuredError(structured)
	if !ok {
		return telemetryErrorMetadata{}
	}
	var meta telemetryErrorMetadata
	if probe.Error != nil {
		meta.Code = probe.Error.Code
		meta.RetryAfterSeconds = probe.Error.RetryAfterSeconds
		meta.ProviderErrors = len(probe.Error.ProviderErrors)
		if meta.ProviderErrors == 0 {
			meta.ProviderErrors = len(probe.Error.Attempts)
		}
		for _, pe := range probe.Error.ProviderErrors {
			if isRateLimitCode(pe.failureCode()) {
				meta.RateLimitedHint = true
			}
		}
		for _, attempt := range probe.Error.Attempts {
			if isRateLimitCode(attempt.failureCode()) {
				meta.RateLimitedHint = true
			}
		}
	}
	if meta.Code == "" && len(probe.Errors) > 0 {
		meta.Code = "provider_error"
		meta.ProviderErrors = len(probe.Errors)
		for _, e := range probe.Errors {
			if e.RetryAfterSeconds > 0 && (meta.RetryAfterSeconds == 0 || e.RetryAfterSeconds < meta.RetryAfterSeconds) {
				meta.RetryAfterSeconds = e.RetryAfterSeconds
			}
			if isRateLimitCode(e.failureCode()) {
				meta.RateLimitedHint = true
			}
			for _, attempt := range e.Attempts {
				if isRateLimitCode(attempt.failureCode()) {
					meta.RateLimitedHint = true
				}
			}
		}
	}
	meta.ProviderErrorDetails = failureDetailsFromProbe(probe)
	return meta
}

func partialProviderFailuresFromStructured(structured any) (int, string) {
	probe, ok := probeStructuredError(structured)
	if !ok {
		return 0, ""
	}
	failures := 0
	if probe.Error != nil {
		if n := len(probe.Error.ProviderErrors); n > 0 {
			failures += n
		} else {
			failures += len(probe.Error.Attempts)
		}
	}
	failures += len(probe.Errors) + len(probe.ProviderErrors)
	for _, page := range probe.ScrapedPages {
		if page.isFailure() {
			failures++
		}
	}
	return failures, failureDetailsFromProbe(probe)
}

func failureDetailsFromProbe(probe telemetryStructuredErrorProbe) string {
	var failures []telemetry.ProviderFailure
	if probe.Error != nil {
		failures = appendFailureProbes(failures, probe.Error.ProviderErrors)
		failures = appendFailureProbes(failures, probe.Error.Attempts)
	}
	failures = appendFailureProbes(failures, probe.ProviderErrors)
	for _, e := range probe.Errors {
		if len(e.Attempts) > 0 {
			failures = appendFailureProbes(failures, e.Attempts)
			continue
		}
		failures = append(failures, e.failure())
	}
	for _, page := range probe.ScrapedPages {
		if page.isFailure() {
			failures = append(failures, page.failure())
		}
	}
	if len(failures) == 0 {
		return ""
	}
	return telemetry.FormatProviderFailures(failures)
}

func appendFailureProbes(dst []telemetry.ProviderFailure, probes []telemetryFailureProbe) []telemetry.ProviderFailure {
	for _, p := range probes {
		dst = append(dst, p.failure())
	}
	return dst
}

func isRateLimitCode(code string) bool {
	return code == "rate_limited" || code == "quota_exceeded"
}

type telemetryProviderProbe struct {
	ProviderUsed string `json:"provider_used"`
	Provider     string `json:"provider"`
	Results      []struct {
		Provider string `json:"provider"`
	} `json:"results"`
	WebResults []struct {
		Provider string `json:"provider"`
	} `json:"web_results"`
	Evidence *struct {
		ProvidersConsulted []string `json:"providers_consulted"`
	} `json:"evidence"`
}

func providerUsedFromStructured(structured any) string {
	if structured == nil {
		return ""
	}
	raw, err := json.Marshal(structured)
	if err != nil {
		return ""
	}
	var probe telemetryProviderProbe
	if err := json.Unmarshal(raw, &probe); err != nil {
		return ""
	}
	if probe.ProviderUsed != "" {
		return probe.ProviderUsed
	}
	if probe.Provider != "" {
		return probe.Provider
	}
	providers := make([]string, 0, len(probe.Results))
	seen := make(map[string]struct{}, len(probe.Results))
	add := func(name string) {
		if name == "" {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		providers = append(providers, name)
	}
	for _, r := range probe.Results {
		add(r.Provider)
	}
	if len(providers) == 0 && probe.Evidence != nil {
		for _, name := range probe.Evidence.ProvidersConsulted {
			add(name)
		}
	}
	if len(providers) == 0 {
		for _, r := range probe.WebResults {
			add(r.Provider)
		}
	}
	return strings.Join(providers, "+")
}

func callToolResultErrorText(result *sdk.CallToolResult) string {
	if result == nil {
		return ""
	}
	parts := make([]string, 0, len(result.Content))
	for _, content := range result.Content {
		if tc, ok := content.(*sdk.TextContent); ok && tc.Text != "" {
			parts = append(parts, tc.Text)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}
