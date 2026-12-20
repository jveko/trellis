package xai

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jveko/trellis/internal/provider"
)

const (
	synthesisMaxSources     = 20
	synthesisMaxSourceRunes = 1200
)

// Synthesize answers query using only the provided citations and returns a
// plain-text answer with [n] citation markers.
func (p *Provider) Synthesize(ctx context.Context, query string, citations []provider.Citation) (string, error) {
	if len(citations) > synthesisMaxSources {
		citations = citations[:synthesisMaxSources]
	}
	reqBody := responsesRequest{
		Model: p.model,
		Input: []inputMessage{{
			Role:    "user",
			Content: buildSynthesisPrompt(query, citations),
		}},
		Tools: []searchTool{},
		Store: false,
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return "", fmt.Errorf("xai: encode synthesis request: %w", err)
	}
	var resp responsesResponse
	err = provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		MaxAttempts:       3,
		Breaker:           p.breaker,
		AuthFailure:       xaiInvalidKey,
		ForbiddenTerminal: true,
		DefaultCooldown:   time.Second,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/responses", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		return req, nil
	}, &resp)
	if err != nil {
		return "", err
	}
	answer := strings.TrimSpace(extractAnswer(resp))
	if answer == "" {
		return "", errors.New("xai: empty synthesis")
	}
	return answer, nil
}

func buildSynthesisPrompt(query string, citations []provider.Citation) string {
	var b strings.Builder
	b.WriteString("Answer the research question using ONLY the numbered sources below.\n\n")
	b.WriteString("Question: ")
	b.WriteString(strings.TrimSpace(query))
	b.WriteString("\n\nSources:\n")
	for i, citation := range citations {
		fmt.Fprintf(&b, "[%d] %s — %s\n", i+1, strings.TrimSpace(citation.Title), strings.TrimSpace(citation.URL))
		excerpt := strings.TrimSpace(citation.Content)
		if excerpt == "" {
			excerpt = strings.TrimSpace(citation.Snippet)
		}
		if excerpt != "" {
			excerpt, _ = provider.Truncate(excerpt, synthesisMaxSourceRunes)
			b.WriteString(excerpt)
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}
	b.WriteString("Instructions:\n")
	b.WriteString("- Answer the question using ONLY these sources.\n")
	b.WriteString("- Cite every claim with [i] matching the source number.\n")
	b.WriteString("- Do not cite numbers that are not listed above.\n")
	b.WriteString("- Do not invent facts not present in the sources.\n")
	b.WriteString("- Return a concise plain-text answer.")
	return b.String()
}
