package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/jveko/trellis/internal/eval"
)

const (
	defaultJudgeBaseURL = "https://ai.porsed.com/v1"
	defaultJudgeTimeout = 30 * time.Second

	maxJudgeResponseBytes = 1 << 20
	maxJudgeSnippetRunes  = 300
	maxJudgeItems         = 10
)

const judgeSystemPrompt = `You are grading a web search system's results for a user query.
Return exactly one JSON object of the form {"score": <number between 0 and 1>} and nothing else.
Score relevance and answer quality against the query and reference answer/gold URLs:
1.0 = fully correct and well supported; 0.7-0.9 = mostly correct with minor gaps;
0.4-0.6 = partial or tangential; 0.1-0.3 = mostly irrelevant; 0.0 = no useful support.
Judge only relevance and answer quality; ignore latency and cost.`

// judgeConfig configures an OpenAI-compatible /chat/completions judge.
type judgeConfig struct {
	Model   string
	BaseURL string
	APIKey  string
	Timeout time.Duration
}

// resolveJudgeConfig resolves the optional judge settings. An empty model
// disables the judge. Base URL precedence is flag, then
// TRELLIS_NEWAPI_BASE_URL, then defaultJudgeBaseURL. API key precedence is
// TRELLIS_NEWAPI_API_KEY, then NEWAPI_API_KEY.
func resolveJudgeConfig(model, baseURLFlag string, timeout time.Duration, getenv func(string) string) (judgeConfig, error) {
	model = strings.TrimSpace(model)
	if model == "" {
		return judgeConfig{}, nil
	}
	if timeout <= 0 {
		return judgeConfig{}, fmt.Errorf("invalid judge timeout %s (must be > 0)", timeout)
	}
	baseURL := strings.TrimSpace(baseURLFlag)
	if baseURL == "" {
		baseURL = strings.TrimSpace(getenv("TRELLIS_NEWAPI_BASE_URL"))
	}
	if baseURL == "" {
		baseURL = defaultJudgeBaseURL
	}
	baseURL = strings.TrimRight(baseURL, "/")
	parsed, err := url.Parse(baseURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return judgeConfig{}, fmt.Errorf("invalid judge base URL %q", baseURL)
	}
	apiKey := strings.TrimSpace(getenv("TRELLIS_NEWAPI_API_KEY"))
	if apiKey == "" {
		apiKey = strings.TrimSpace(getenv("NEWAPI_API_KEY"))
	}
	if apiKey == "" {
		return judgeConfig{}, errors.New("judge requires TRELLIS_NEWAPI_API_KEY or NEWAPI_API_KEY")
	}
	return judgeConfig{
		Model:   model,
		BaseURL: baseURL,
		APIKey:  apiKey,
		Timeout: timeout,
	}, nil
}

type llmJudge struct {
	cfg    judgeConfig
	client *http.Client
}

func newLLMJudge(cfg judgeConfig) *llmJudge {
	return &llmJudge{
		cfg:    cfg,
		client: &http.Client{Timeout: cfg.Timeout},
	}
}

type judgeChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type judgeChatRequest struct {
	Model       string             `json:"model"`
	Messages    []judgeChatMessage `json:"messages"`
	Temperature float64            `json:"temperature"`
}

type judgeChatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
}

type judgeItem struct {
	Title   string `json:"title,omitempty"`
	URL     string `json:"url,omitempty"`
	Snippet string `json:"snippet,omitempty"`
	Content string `json:"content,omitempty"`
}

type judgePayload struct {
	Query      string         `json:"query"`
	GoldAnswer string         `json:"gold_answer,omitempty"`
	GoldURLs   []eval.GoldURL `json:"gold_urls,omitempty"`
	Answer     string         `json:"answer,omitempty"`
	Results    []judgeItem    `json:"results"`
}

func (j *llmJudge) score(ctx context.Context, c eval.Case, obs eval.Observation) (float64, error) {
	payload := judgePayload{
		Query:      c.Query,
		GoldAnswer: c.GoldAnswer,
		GoldURLs:   c.GoldURLs,
		Answer:     truncateRunes(obs.Answer, 2000),
		Results:    make([]judgeItem, 0, min(maxJudgeItems, len(obs.Items))),
	}
	for i, item := range obs.Items {
		if i >= maxJudgeItems {
			break
		}
		payload.Results = append(payload.Results, judgeItem{
			Title:   truncateRunes(item.Title, maxJudgeSnippetRunes),
			URL:     item.URL,
			Snippet: truncateRunes(item.Snippet, maxJudgeSnippetRunes),
			Content: truncateRunes(item.Content, maxJudgeSnippetRunes*2),
		})
	}
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return 0, fmt.Errorf("judge: encode payload: %w", err)
	}

	reqBody, err := json.Marshal(judgeChatRequest{
		Model: j.cfg.Model,
		Messages: []judgeChatMessage{
			{Role: "system", Content: judgeSystemPrompt},
			{Role: "user", Content: string(payloadJSON)},
		},
		Temperature: 0,
	})
	if err != nil {
		return 0, fmt.Errorf("judge: encode request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, j.cfg.BaseURL+"/chat/completions", bytes.NewReader(reqBody))
	if err != nil {
		return 0, fmt.Errorf("judge: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+j.cfg.APIKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := j.client.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, fmt.Errorf("judge: %w", ctxErr)
		}
		return 0, fmt.Errorf("judge: request failed: %w", err)
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxJudgeResponseBytes))
	_ = resp.Body.Close()
	if readErr != nil {
		return 0, fmt.Errorf("judge: read response: %w", readErr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, fmt.Errorf("judge: HTTP %d: %s", resp.StatusCode, snipJudgeBody(body))
	}

	var decoded judgeChatResponse
	if err := json.Unmarshal(body, &decoded); err != nil {
		return 0, fmt.Errorf("judge: decode response: %w", err)
	}
	if len(decoded.Choices) == 0 {
		return 0, errors.New("judge: response has no choices")
	}
	return parseJudgeScore(decoded.Choices[0].Message.Content)
}

func parseJudgeScore(content string) (float64, error) {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return 0, errors.New("judge: empty score content")
	}
	if strings.HasPrefix(trimmed, "```") {
		if idx := strings.Index(trimmed, "\n"); idx >= 0 {
			trimmed = trimmed[idx+1:]
		}
		if idx := strings.LastIndex(trimmed, "```"); idx >= 0 {
			trimmed = trimmed[:idx]
		}
		trimmed = strings.TrimSpace(trimmed)
	}
	start := strings.Index(trimmed, "{")
	end := strings.LastIndex(trimmed, "}")
	if start < 0 || end < start {
		return 0, fmt.Errorf("judge: score content is not a JSON object")
	}
	var parsed struct {
		Score *float64 `json:"score"`
	}
	if err := json.Unmarshal([]byte(trimmed[start:end+1]), &parsed); err != nil {
		return 0, fmt.Errorf("judge: decode score: %w", err)
	}
	if parsed.Score == nil {
		return 0, errors.New("judge: score field is missing")
	}
	score := *parsed.Score
	if math.IsNaN(score) || math.IsInf(score, 0) {
		return 0, errors.New("judge: score is not finite")
	}
	if score < 0 {
		score = 0
	}
	if score > 1 {
		score = 1
	}
	return score, nil
}

func truncateRunes(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit])
}

func snipJudgeBody(body []byte) string {
	text := strings.Join(strings.Fields(string(body)), " ")
	return truncateRunes(text, 240)
}

// applyJudge scores every non-error observation concurrently, bounded by
// concurrency. Failed judge calls set JudgeError on the observation and leave
// JudgeScore unset rather than aborting the run.
func applyJudge(cases []eval.Case, observations []eval.Observation, judge *llmJudge, concurrency int) {
	if judge == nil {
		return
	}
	caseByID := make(map[string]eval.Case, len(cases))
	for _, c := range cases {
		caseByID[c.ID] = c
	}
	indices := make([]int, 0, len(observations))
	for i := range observations {
		if observations[i].Error != "" || observations[i].Provider == eval.PolicyOracle {
			continue
		}
		indices = append(indices, i)
	}
	if len(indices) == 0 {
		return
	}
	workers := concurrency
	if workers > len(indices) {
		workers = len(indices)
	}
	if workers < 1 {
		workers = 1
	}

	jobCh := make(chan int)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobCh {
				obs := &observations[idx]
				c, ok := caseByID[obs.CaseID]
				if !ok {
					obs.JudgeError = fmt.Sprintf("judge: unknown case_id %q", obs.CaseID)
					continue
				}
				ctx, cancel := context.WithTimeout(context.Background(), judge.cfg.Timeout)
				score, err := judge.score(ctx, c, *obs)
				cancel()
				if err != nil {
					obs.JudgeError = err.Error()
					continue
				}
				obs.JudgeScore = &score
			}
		}()
	}
	for _, idx := range indices {
		jobCh <- idx
	}
	close(jobCh)
	wg.Wait()
}
