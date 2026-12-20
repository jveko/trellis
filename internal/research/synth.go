package research

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/jveko/trellis/internal/provider"
)

var synthesisCitationPattern = regexp.MustCompile(`\[(\d+)\]`)

// applySynthesis calls the configured synthesizer on the full response's
// citation sources and validates that the answer only cites listed sources.
func (a *Aggregator) applySynthesis(ctx context.Context, query string, full *Response) error {
	if a.synthesizer == nil {
		return fmt.Errorf("%w: configure xAI", ErrSynthesisUnavailable)
	}
	sources := synthesisSources(full)
	answer, err := a.synthesizer.Synthesize(ctx, query, sources)
	if err != nil {
		return fmt.Errorf("research synthesis failed: %w", err)
	}
	answer = strings.TrimSpace(answer)
	if err := validateSynthesisCitations(answer, len(sources)); err != nil {
		return err
	}
	full.Answer = answer
	return nil
}

func synthesisSources(full *Response) []provider.Citation {
	var sources []provider.Citation
	if len(full.Citations) > 0 {
		sources = append(sources, full.Citations...)
	} else {
		sources = buildCitations(full.WebResults, full.SocialResults)
	}
	contentByURL := make(map[string]string, len(full.ScrapedPages)+len(full.WebResults))
	for i := range full.ScrapedPages {
		page := &full.ScrapedPages[i]
		content := strings.TrimSpace(page.Content)
		if content == "" {
			content = strings.TrimSpace(page.Excerpt)
		}
		if key := normalizedURLKey(page.URL); key != "" && content != "" {
			contentByURL[key] = content
		}
	}
	for _, list := range [][]provider.SearchResult{full.WebResults, full.SocialResults} {
		for i := range list {
			content := strings.TrimSpace(list[i].Content)
			if content == "" {
				continue
			}
			if key := normalizedURLKey(list[i].URL); key != "" {
				if _, exists := contentByURL[key]; !exists {
					contentByURL[key] = content
				}
			}
		}
	}
	for i := range sources {
		if sources[i].Content != "" {
			continue
		}
		if content := contentByURL[normalizedURLKey(sources[i].URL)]; content != "" {
			sources[i].Content = content
		}
	}
	if len(sources) > maxSynthesisSources {
		sources = sources[:maxSynthesisSources]
	}
	return sources
}

func validateSynthesisCitations(answer string, sourceCount int) error {
	matches := synthesisCitationPattern.FindAllStringSubmatch(answer, -1)
	if len(matches) == 0 {
		return fmt.Errorf("synthesis citations invalid: answer contains no citation markers")
	}
	for _, match := range matches {
		marker := match[1]
		n, err := strconv.Atoi(marker)
		if err != nil {
			return fmt.Errorf("synthesis citations invalid: malformed citation [%s]", marker)
		}
		if n < 1 || n > sourceCount {
			return fmt.Errorf("synthesis citations invalid: citation [%d] outside source range 1..%d", n, sourceCount)
		}
	}
	return nil
}
