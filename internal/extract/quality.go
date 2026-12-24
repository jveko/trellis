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
	softNotFoundMaxRunes    = 800
	softNotFoundTitleRunes  = 200
	softNotFoundLeadRunes   = 240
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

// softNotFoundExactShells are short exact title/content shells that identify a
// not-found page on their own. Substrings such as documentation titles like
// "404 Not Found - HTTP | MDN" are not matched.
var softNotFoundExactShells = [...]string{
	"404",
	"404 not found",
	"404 error",
	"error 404",
	"not found",
	"page not found",
	"page doesn't exist",
	"page does not exist",
	"page cannot be found",
	"page can't be found",
	"page could not be found",
	"page was not found",
	"missing page",
	"file not found",
	"content not found",
	"document not found",
	"resource not found",
}

// softNotFoundLeadPhrases identify not-found error shells from the leading
// content of a short page. Generic status-code mentions are excluded so
// documentation about HTTP 404 is not treated as a missing page.
var softNotFoundLeadPhrases = [...]string{
	"page not found",
	"404 page not found",
	"file does not exist",
	"no such file or directory",
	"page doesn't exist",
	"page does not exist",
	"page cannot be found",
	"page can't be found",
	"page could not be found",
	"page was not found",
	"page you are looking for",
	"page you requested",
	"page you were looking for",
	"that page doesn't exist",
	"that page does not exist",
	"this page doesn't exist",
	"this page does not exist",
	"this page cannot be found",
	"this page can't be found",
	"this page could not be found",
	"this page was not found",
	"couldn't find that page",
	"could not find that page",
	"can't find that page",
	"cannot find that page",
	"couldn't find the page",
	"could not find the page",
	"can't find the page",
	"cannot find the page",
	"we couldn't find",
	"we could not find",
	"we can't find",
	"we cannot find",
	"the requested url was not found",
	"requested page was not found",
	"requested page could not be found",
	"file not found",
	"content not found",
	"document not found",
	"resource not found",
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

// isSoftNotFoundPage reports whether a short extracted page is a not-found
// error shell. It requires a small page plus an exact shell title/content or a
// strong missing-page phrase in the leading content, so substantive
// documentation about HTTP 404 is not rejected by a title substring alone.
func isSoftNotFoundPage(title, content string) bool {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" || utf8.RuneCountInString(trimmed) > softNotFoundMaxRunes {
		return false
	}
	if isExactSoftNotFoundShell(title) || isExactSoftNotFoundShell(content) {
		return true
	}
	lead := normalizedSoftNotFoundPreview(content, softNotFoundLeadRunes)
	for _, phrase := range softNotFoundLeadPhrases {
		if strings.Contains(lead, phrase) {
			return true
		}
	}
	return false
}

func isExactSoftNotFoundShell(text string) bool {
	normalized := strings.Trim(normalizedSoftNotFoundPreview(text, softNotFoundTitleRunes), " .!|:-–—")
	if normalized == "" {
		return false
	}
	for _, shell := range softNotFoundExactShells {
		if normalized == shell {
			return true
		}
	}
	return false
}

func normalizedSoftNotFoundPreview(raw string, limit int) string {
	preview := normalizedPreview(raw, limit)
	if strings.ContainsAny(preview, "\u2018\u2019") {
		preview = strings.NewReplacer("\u2018", "'", "\u2019", "'").Replace(preview)
	}
	return preview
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
