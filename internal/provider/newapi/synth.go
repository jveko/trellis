package newapi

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

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatCompletionsRequest struct {
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	Temperature float64       `json:"temperature"`
	MaxTokens   int           `json:"max_tokens"`
	Stream      bool          `json:"stream"`
}

type chatCompletionsResponse struct {
	Choices []chatChoice `json:"choices"`
}

type chatChoice struct {
	Message      chatMessage `json:"message"`
	FinishReason string      `json:"finish_reason"`
}

// Synthesize answers query using only the provided citations and returns a
// plain-text answer with [n] citation markers.
func (p *Provider) Synthesize(ctx context.Context, query string, citations []provider.Citation) (string, error) {
	if len(citations) > synthesisMaxSources {
		citations = citations[:synthesisMaxSources]
	}
	reqBody := chatCompletionsRequest{
		Model: p.model,
		Messages: []chatMessage{{
			Role:    "user",
			Content: buildSynthesisPrompt(query, citations),
		}},
		Temperature: 0,
		MaxTokens:   synthesisMaxTokens,
		Stream:      false,
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return "", fmt.Errorf("newapi: encode synthesis request: %w", err)
	}
	var resp chatCompletionsResponse
	err = provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		MaxAttempts:       3,
		Breaker:           p.breaker,
		ForbiddenTerminal: true,
		DefaultCooldown:   time.Second,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/chat/completions", bytes.NewReader(body))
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
	if len(resp.Choices) == 0 {
		return "", errors.New("newapi: empty synthesis")
	}
	choice := resp.Choices[0]
	if choice.FinishReason == "length" {
		return "", errors.New("newapi: synthesis truncated (finish_reason=length)")
	}
	answer := strings.TrimSpace(choice.Message.Content)
	if answer == "" {
		return "", errors.New("newapi: empty synthesis")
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
