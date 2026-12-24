package app

import (
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	trellismcp "github.com/jveko/trellis/internal/mcp"
	"github.com/jveko/trellis/internal/store"
)

type mcpSchemaProperty struct {
	Enum  []string `json:"enum"`
	AnyOf []struct {
		Type  string   `json:"type"`
		Enum  []string `json:"enum"`
		Items *struct {
			Enum []string `json:"enum"`
		} `json:"items"`
	} `json:"anyOf"`
}

type mcpToolSnapshot struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	InputSchema struct {
		Properties map[string]mcpSchemaProperty `json:"properties"`
	} `json:"inputSchema"`
}

type mcpToolListResponse struct {
	Result struct {
		Tools []mcpToolSnapshot `json:"tools"`
	} `json:"result"`
}

func mcpListToolsSnapshot(t *testing.T, handler http.Handler) map[string]mcpToolSnapshot {
	t.Helper()
	rec := doJSONRequestWithHeaders(t, handler, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/list",
		"params":  map[string]any{},
	}, map[string]string{"Accept": "application/json, text/event-stream"})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /mcp tools/list status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
	}
	var response mcpToolListResponse
	decodeJSON(t, rec.Body.Bytes(), &response)
	out := make(map[string]mcpToolSnapshot, len(response.Result.Tools))
	for _, tool := range response.Result.Tools {
		out[tool.Name] = tool
	}
	return out
}

func mcpProviderArrayEnum(prop mcpSchemaProperty) []string {
	for _, branch := range prop.AnyOf {
		if branch.Type == "array" && branch.Items != nil {
			return branch.Items.Enum
		}
	}
	return nil
}

func TestAppMCPProviderSetsRefreshOnLiveKeyChanges(t *testing.T) {
	t.Parallel()
	cfg := loadTestConfig(t, nil)
	application := newTestApp(t, cfg, "mcp-refresh")
	handler := application.Handler()
	adminToken, err := application.store.CreateTokenWithRole("admin", store.TokenRoleAdmin, 0, 0)
	if err != nil {
		t.Fatalf("CreateTokenWithRole: %v", err)
	}
	authHeaders := map[string]string{"Authorization": "Bearer " + adminToken.Token}
	addKey := func(provider, key string) int64 {
		t.Helper()
		rec := doJSONRequestWithHeaders(t, handler, http.MethodPost, "/v1/keys", map[string]any{
			"provider": provider,
			"key":      key,
			"label":    "refresh",
		}, authHeaders)
		if rec.Code != http.StatusCreated {
			t.Fatalf("add %s key status = %d, want 201; body: %s", provider, rec.Code, rec.Body.Bytes())
		}
		var created adminKeyEnvelope
		decodeJSON(t, rec.Body.Bytes(), &created)
		return created.Key.ID
	}
	patchKey := func(id int64, active bool) {
		t.Helper()
		rec := doJSONRequestWithHeaders(t, handler, http.MethodPatch, fmt.Sprintf("/v1/keys/%d", id), map[string]any{"active": active}, authHeaders)
		if rec.Code != http.StatusOK {
			t.Fatalf("patch key %d active=%v status = %d, want 200; body: %s", id, active, rec.Code, rec.Body.Bytes())
		}
	}
	assertEnums := func(tools map[string]mcpToolSnapshot, search, extract, mapNames []string) {
		t.Helper()
		if got := tools["search"].InputSchema.Properties["provider"].Enum; !reflect.DeepEqual(got, search) {
			t.Errorf("search provider enum = %v, want %v", got, search)
		}
		if got := tools["extract_url"].InputSchema.Properties["provider"].Enum; !reflect.DeepEqual(got, extract) {
			t.Errorf("extract provider enum = %v, want %v", got, extract)
		}
		if got := tools["trellis_map"].InputSchema.Properties["provider"].Enum; !reflect.DeepEqual(got, mapNames) {
			t.Errorf("map provider enum = %v, want %v", got, mapNames)
		}
	}

	tools := mcpListToolsSnapshot(t, handler)
	assertEnums(tools, []string{"auto"}, []string{"auto", "native"}, []string{"auto"})
	initialServer := application.MCPServer()
	if again := application.MCPServer(); again != initialServer {
		t.Fatalf("MCPServer rebuilt without provider-set change")
	}

	tavilyID := addKey("tavily", "tvly-live-refresh-123456")
	tools = mcpListToolsSnapshot(t, handler)
	assertEnums(tools, []string{"auto", "tavily"}, []string{"auto", "tavily", "native"}, []string{"auto", "tavily"})
	if !strings.Contains(tools["extract_url"].Description, "fallback chain: tavily, native") {
		t.Errorf("extract description missing reflected chain: %s", tools["extract_url"].Description)
	}
	if !strings.Contains(tools["trellis_map"].Description, "configured map provider chain: tavily") {
		t.Errorf("map description missing reflected chain: %s", tools["trellis_map"].Description)
	}
	if refreshed := application.MCPServer(); refreshed == initialServer {
		t.Fatalf("MCPServer not rebuilt after key add")
	}

	patchKey(tavilyID, false)
	tools = mcpListToolsSnapshot(t, handler)
	assertEnums(tools, []string{"auto"}, []string{"auto", "native"}, []string{"auto"})

	patchKey(tavilyID, true)
	tools = mcpListToolsSnapshot(t, handler)
	assertEnums(tools, []string{"auto", "tavily"}, []string{"auto", "tavily", "native"}, []string{"auto", "tavily"})

	rec := doJSONRequestWithHeaders(t, handler, http.MethodDelete, fmt.Sprintf("/v1/keys/%d", tavilyID), nil, authHeaders)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete key status = %d, want 204; body: %s", rec.Code, rec.Body.Bytes())
	}
	tools = mcpListToolsSnapshot(t, handler)
	assertEnums(tools, []string{"auto"}, []string{"auto", "native"}, []string{"auto"})

	addKey("firecrawl", "fc-live-refresh-123456")
	tools = mcpListToolsSnapshot(t, handler)
	assertEnums(tools, []string{"auto", "firecrawl"}, []string{"auto", "firecrawl", "native"}, []string{"auto", "firecrawl"})
	if strings.Contains(tools["extract_url"].Description, "currently unavailable") {
		t.Errorf("extract description still advertises unavailable structured extraction: %s", tools["extract_url"].Description)
	}
	if strings.Contains(tools["trellis_map"].Description, "currently unavailable") {
		t.Errorf("map description still advertises unavailable capabilities: %s", tools["trellis_map"].Description)
	}

	// Adding tavily after firecrawl keeps registry order in every tool enum.
	addKey("tavily", "tvly-live-refresh-654321")
	tools = mcpListToolsSnapshot(t, handler)
	assertEnums(tools, []string{"auto", "firecrawl", "tavily"}, []string{"auto", "firecrawl", "tavily", "native"}, []string{"auto", "firecrawl", "tavily"})
}

func TestAppMCPHealthZeroKeyDeployment(t *testing.T) {
	t.Parallel()
	cfg := loadTestConfig(t, nil)
	application := newTestApp(t, cfg, "mcp-health-zero")
	rec := doJSONRequestWithHeaders(t, application.Handler(), http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "trellis_health",
			"arguments": map[string]any{},
		},
	}, map[string]string{"Accept": "application/json, text/event-stream"})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /mcp health status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
	}
	var response struct {
		Result struct {
			IsError           bool                    `json:"isError"`
			StructuredContent trellismcp.HealthResult `json:"structuredContent"`
		} `json:"result"`
	}
	decodeJSON(t, rec.Body.Bytes(), &response)
	if response.Result.IsError {
		t.Fatalf("health tool error: %s", rec.Body.Bytes())
	}
	got := response.Result.StructuredContent
	if !got.Healthy {
		t.Errorf("healthy = false, want true with built-in native extractor configured")
	}
	if got.ConfiguredProviders != 1 {
		t.Errorf("configured_providers = %d, want 1 (native)", got.ConfiguredProviders)
	}
	if len(got.Capabilities.Search) != 0 || len(got.Capabilities.Map) != 0 {
		t.Errorf("capabilities search=%v map=%v, want empty", got.Capabilities.Search, got.Capabilities.Map)
	}
	if want := []string{"native"}; !reflect.DeepEqual(got.Capabilities.Extract, want) {
		t.Errorf("capabilities.extract = %v, want %v", got.Capabilities.Extract, want)
	}
	native := findHealthStatus(t, got.Providers, "native")
	if !native.Configured || native.Status != "ok" || !native.Extract || native.Search || native.Map {
		t.Errorf("native health = %+v, want configured ok extract-only without map", native)
	}
}

func TestAppMCPEffectiveExtractAllowlist(t *testing.T) {
	t.Parallel()
	cfg := loadTestConfig(t, map[string]string{
		"TRELLIS_FIRECRAWL_API_KEY": "fc-key-1",
		"TRELLIS_EXA_API_KEY":       "exa-key-1",
	})
	cfg.ExtractPriority = []string{"exa"}
	application := newTestApp(t, cfg, "mcp-allowlist")
	handler := application.Handler()

	tools := mcpListToolsSnapshot(t, handler)
	if got, want := tools["extract_url"].InputSchema.Properties["provider"].Enum, []string{"auto", "exa", "native"}; !reflect.DeepEqual(got, want) {
		t.Errorf("extract provider enum = %v, want %v with firecrawl omitted by extract allowlist", got, want)
	}
	if got, want := mcpProviderArrayEnum(tools["extract_url"].InputSchema.Properties["providers"]), []string{"exa", "native"}; !reflect.DeepEqual(got, want) {
		t.Errorf("extract providers item enum = %v, want %v with firecrawl omitted by extract allowlist", got, want)
	}
	desc := tools["extract_url"].Description
	if !strings.Contains(desc, "fallback chain: exa, native") {
		t.Errorf("extract description chain missing allowlisted chain: %s", desc)
	}
	if strings.Contains(desc, "fallback chain: firecrawl") || strings.Contains(desc, "exa, firecrawl") {
		t.Errorf("extract description includes omitted firecrawl: %s", desc)
	}
	if !strings.Contains(desc, "currently unavailable") {
		t.Errorf("extract description missing unavailable structured extraction note when firecrawl is omitted: %s", desc)
	}
	if got, want := tools["search"].InputSchema.Properties["provider"].Enum, []string{"auto", "exa", "firecrawl"}; !reflect.DeepEqual(got, want) {
		t.Errorf("search provider enum = %v, want %v; allowlist is extract-only", got, want)
	}
	if got, want := tools["trellis_map"].InputSchema.Properties["provider"].Enum, []string{"auto", "firecrawl"}; !reflect.DeepEqual(got, want) {
		t.Errorf("map provider enum = %v, want %v; allowlist is extract-only", got, want)
	}
}
