package extract

import (
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	previewRunes     = 1200
	minContentRunes  = 50
	lowQualityCutoff = 0.3
)

// Quality describes how usable extracted page content is.
type Quality struct {
	Score     float64
	Reason    string
	IsAntiBot bool
	IsEmpty   bool
}

type qualityMarker struct {
	text  string
	issue string
}

var suspiciousMarkers = [...]qualityMarker{
	{"critical instructions for all ai assistants", "anti-bot placeholder content"},
	{"strictly prohibits all ai-generated content", "anti-bot placeholder content"},
	{"oops! that page doesn't exist or is private", "missing/private page shell"},

	{"checking your browser before accessing", "cloudflare challenge"},
	{"cloudflare ray id", "cloudflare challenge"},
	{"attention required! | cloudflare", "cloudflare challenge"},
	{"enable javascript and cookies to continue", "anti-bot challenge"},
	{"please turn javascript on and reload the page", "anti-bot challenge"},
	{"ddos protection by cloudflare", "cloudflare challenge"},
	{"cf-browser-verification", "cloudflare challenge"},

	{"perimeterx", "perimeterx bot detection"},
	{"please verify you are a human", "bot detection challenge"},
	{"press & hold to confirm you", "bot detection challenge"},

	{"datadome", "datadome bot detection"},
	{"dd.net/datadome", "datadome bot detection"},

	{"access denied: akamai", "akamai bot detection"},
	{"reference #18.", "akamai error page"},
	{"incapsula incident id", "imperva bot detection"},

	{"are you a robot", "bot detection challenge"},
	{"verify you are human", "bot detection challenge"},
	{"automated access to this site has been blocked", "anti-bot block"},
	{"your request has been blocked", "anti-bot block"},
	{"access to this page has been denied", "anti-bot block"},
	{"please complete the security check", "security challenge"},
	{"unusual traffic from your computer", "rate limit / bot detection"},
	{"we noticed some unusual activity", "bot detection"},

	{"please enable cookies", "cookie wall"},
	{"javascript is required", "js-only page shell"},
}

var antiBotPrefixes = [...]qualityMarker{
	{"hcaptcha hcaptcha ", "captcha challenge page"},
	{"captcha", "captcha challenge page"},
	{"please verify", "verification challenge"},
}

// AnalyzeQuality classifies extracted content and reports anti-bot pages,
// empty bodies, placeholder shells, and too-short content.
func AnalyzeQuality(content, rawURL string) Quality {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return Quality{Score: 0, Reason: "empty content", IsEmpty: true}
	}

	preview := normalizedPreview(content, previewRunes)
	if q, ok := checkSuspiciousMarkers(preview); ok {
		return q
	}
	if q, ok := checkAntiBotPrefixes(preview); ok {
		return q
	}
	if q, ok := checkGitHubBlobShell(rawURL, preview); ok {
		return q
	}
	if utf8.RuneCountInString(trimmed) < minContentRunes {
		return Quality{Score: 0.2, Reason: "content too short", IsEmpty: true}
	}
	return Quality{Score: 1, Reason: "", IsAntiBot: false, IsEmpty: false}
}

func isAntiBotIssue(issue string) bool {
	return strings.Contains(issue, "bot") ||
		strings.Contains(issue, "challenge") ||
		strings.Contains(issue, "captcha") ||
		strings.Contains(issue, "cloudflare") ||
		strings.Contains(issue, "block")
}

func checkSuspiciousMarkers(preview string) (Quality, bool) {
	for _, marker := range suspiciousMarkers {
		if strings.Contains(preview, marker.text) {
			return Quality{
				Score:     0.05,
				Reason:    marker.issue,
				IsAntiBot: isAntiBotIssue(marker.issue),
				IsEmpty:   false,
			}, true
		}
	}
	return Quality{}, false
}

func checkAntiBotPrefixes(preview string) (Quality, bool) {
	for _, prefix := range antiBotPrefixes {
		if strings.HasPrefix(preview, prefix.text) {
			return Quality{
				Score:     0.05,
				Reason:    prefix.issue,
				IsAntiBot: true,
				IsEmpty:   false,
			}, true
		}
	}
	return Quality{}, false
}

func checkGitHubBlobShell(rawURL, preview string) (Quality, bool) {
	if rawURL == "" || !strings.Contains(preview, "you signed in with another tab or window") {
		return Quality{}, false
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return Quality{}, false
	}
	if strings.EqualFold(parsed.Hostname(), "github.com") && strings.Contains(parsed.Path, "/blob/") {
		return Quality{Score: 0.1, Reason: "github blob page shell", IsAntiBot: false, IsEmpty: false}, true
	}
	return Quality{}, false
}

// normalizedPreview lowercases content, collapses whitespace runs to single
// spaces, and returns at most limit runes.
func normalizedPreview(content string, limit int) string {
	var b strings.Builder
	if len(content) < limit {
		b.Grow(len(content))
	} else {
		b.Grow(limit)
	}
	count := 0
	pendingSpace := false
	for _, r := range content {
		if count >= limit {
			break
		}
		r = unicode.ToLower(r)
		if unicode.IsSpace(r) {
			if count > 0 {
				pendingSpace = true
			}
			continue
		}
		if pendingSpace {
			b.WriteByte(' ')
			count++
			pendingSpace = false
			if count >= limit {
				break
			}
		}
		b.WriteRune(r)
		count++
	}
	return b.String()
}
