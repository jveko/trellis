package extract

import (
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	previewRunes            = 1200
	minContentRunes         = 50
	lowQualityCutoff        = 0.3
	substantiveContentRunes = 300
	markerNearStartRunes    = 200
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

// weakMarkers are common phrases that also appear in ordinary documentation.
// For substantive content they only trigger rejection together with other
// anti-bot evidence.
var weakMarkers = map[string]struct{}{
	"oops! that page doesn't exist or is private": {},
	"please enable cookies":                       {},
	"javascript is required":                      {},
}

// AnalyzeQuality classifies extracted content and reports anti-bot pages,
// empty bodies, placeholder shells, and too-short content. Short pages are
// checked aggressively; long substantive content requires stronger evidence
// such as multiple markers or a strong challenge marker near the start.
func AnalyzeQuality(content, rawURL string) Quality {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return Quality{Score: 0, Reason: "empty content", IsEmpty: true}
	}

	preview := normalizedPreview(content, previewRunes)
	runeLen := utf8.RuneCountInString(trimmed)
	markerMatches := findSuspiciousMarkers(preview)
	prefixMatches := findAntiBotPrefixes(preview)

	if runeLen <= substantiveContentRunes {
		if len(markerMatches) > 0 {
			return qualityForMarker(markerMatches[0].marker)
		}
		if len(prefixMatches) > 0 {
			return qualityForPrefix(prefixMatches[0])
		}
		if q, ok := checkGitHubBlobShell(rawURL, preview); ok {
			return q
		}
		if runeLen < minContentRunes {
			return Quality{Score: 0.2, Reason: "content too short", IsEmpty: true}
		}
		return Quality{Score: 1, Reason: "", IsAntiBot: false, IsEmpty: false}
	}

	if len(markerMatches) >= 2 {
		return qualityForMarker(markerMatches[0].marker)
	}
	if len(markerMatches) >= 1 && len(prefixMatches) >= 1 {
		return qualityForMarker(markerMatches[0].marker)
	}
	for _, prefix := range prefixMatches {
		if prefix.text == "hcaptcha hcaptcha " {
			return qualityForPrefix(prefix)
		}
	}
	for _, match := range markerMatches {
		if match.runePos < markerNearStartRunes && !isWeakMarker(match.marker) {
			return qualityForMarker(match.marker)
		}
	}
	if q, ok := checkGitHubBlobShell(rawURL, preview); ok {
		return q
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

func isWeakMarker(marker qualityMarker) bool {
	_, weak := weakMarkers[marker.text]
	return weak
}

type markerMatch struct {
	marker  qualityMarker
	runePos int
}

func findSuspiciousMarkers(preview string) []markerMatch {
	var matches []markerMatch
	for _, marker := range suspiciousMarkers {
		if idx := strings.Index(preview, marker.text); idx >= 0 {
			matches = append(matches, markerMatch{
				marker:  marker,
				runePos: utf8.RuneCountInString(preview[:idx]),
			})
		}
	}
	return matches
}

func findAntiBotPrefixes(preview string) []qualityMarker {
	var matches []qualityMarker
	for _, prefix := range antiBotPrefixes {
		if strings.HasPrefix(preview, prefix.text) {
			matches = append(matches, prefix)
		}
	}
	return matches
}

func qualityForMarker(marker qualityMarker) Quality {
	return Quality{
		Score:     0.05,
		Reason:    marker.issue,
		IsAntiBot: isAntiBotIssue(marker.issue),
		IsEmpty:   false,
	}
}

func qualityForPrefix(prefix qualityMarker) Quality {
	return Quality{
		Score:     0.05,
		Reason:    prefix.issue,
		IsAntiBot: true,
		IsEmpty:   false,
	}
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
