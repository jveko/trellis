package search

import (
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/jveko/trellis/internal/provider"
)

// CanonicalCitationKey returns the deduplication key for a citation URL,
// ignoring www., tracking query parameters, and URL fragments.
func CanonicalCitationKey(raw string) string {
	return citationDedupeKey(raw)
}

// citationDedupeKey normalizes a citation URL for deduplication, treating
// www.example.com and example.com as the same host and ignoring tracking
// query parameters.
func citationDedupeKey(raw string) string {
	normalized, ok := provider.NormalizeURL(raw)
	if !ok || normalized == "" {
		return raw
	}
	u, err := url.Parse(normalized)
	if err != nil {
		return normalized
	}
	host := strings.ToLower(u.Hostname())
	if strings.HasPrefix(host, "www.") {
		host = strings.TrimPrefix(host, "www.")
		switch port := u.Port(); {
		case port != "":
			u.Host = net.JoinHostPort(host, port)
		case strings.Contains(host, ":"):
			u.Host = "[" + host + "]"
		default:
			u.Host = host
		}
	}
	if u.RawQuery != "" {
		query := u.Query()
		changed := false
		for key := range query {
			if trackingQueryParam(key) {
				query.Del(key)
				changed = true
			}
		}
		if changed {
			u.RawQuery = query.Encode()
		}
	}
	return u.String()
}

func trackingQueryParam(key string) bool {
	key = strings.ToLower(strings.TrimSpace(key))
	if key == "" {
		return false
	}
	if strings.HasPrefix(key, "utm_") {
		return true
	}
	switch key {
	case "ref", "fbclid", "gclid", "dclid", "msclkid", "mc_cid", "mc_eid",
		"igshid", "yclid", "_hsenc", "_hsmi", "vero_id", "wickedid",
		"oly_anon_id", "oly_enc_id", "rb_clickid", "s_cid", "mkt_tok":
		return true
	default:
		return false
	}
}

type domainRule struct {
	host string
	path string
}

func parseDomainRule(raw string) (domainRule, bool) {
	entry := normalizeDomainEntry(raw)
	if entry == "" {
		return domainRule{}, false
	}
	if i := strings.Index(entry, "://"); i > 0 {
		entry = entry[i+3:]
	} else {
		entry = strings.TrimPrefix(entry, "//")
	}
	host := entry
	path := ""
	if i := strings.IndexByte(entry, '/'); i >= 0 {
		host, path = entry[:i], entry[i:]
	}
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" {
		return domainRule{}, false
	}
	return domainRule{host: host, path: path}, true
}

func compileDomainRules(raw []string) []domainRule {
	rules := make([]domainRule, 0, len(raw))
	for _, item := range raw {
		if rule, ok := parseDomainRule(item); ok {
			rules = append(rules, rule)
		}
	}
	return rules
}

func citationMatchesRules(rawURL string, rules []domainRule) bool {
	if len(rules) == 0 {
		return false
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	for _, rule := range rules {
		if host != rule.host && !strings.HasSuffix(host, "."+rule.host) {
			continue
		}
		if rule.path != "" && rule.path != "/" && !strings.HasPrefix(u.Path, rule.path) {
			continue
		}
		return true
	}
	return false
}

// FilterCitationsByDomains applies include/exclude domain filters to citations
// and returns the kept citations plus a 1-based old-index to new-index map.
func FilterCitationsByDomains(citations []provider.Citation, include, exclude []string) ([]provider.Citation, map[int]int) {
	includeRules := compileDomainRules(include)
	excludeRules := compileDomainRules(exclude)
	if len(includeRules) == 0 && len(excludeRules) == 0 {
		return citations, nil
	}
	kept := make([]provider.Citation, 0, len(citations))
	remap := make(map[int]int, len(citations))
	for i, citation := range citations {
		if len(includeRules) > 0 && !citationMatchesRules(citation.URL, includeRules) {
			continue
		}
		if len(excludeRules) > 0 && citationMatchesRules(citation.URL, excludeRules) {
			continue
		}
		kept = append(kept, citation)
		remap[i+1] = len(kept)
	}
	return kept, remap
}

var citationMarkerPattern = regexp.MustCompile(`\[(\d+(?:\s*,\s*\d+)*)\]`)

// RemapAnswerCitations rewrites [n] markers in an answer to match a filtered
// citation list. Markers for dropped citations are removed; out-of-range
// markers are preserved.
func RemapAnswerCitations(answer string, oldCount int, remap map[int]int) string {
	if answer == "" || oldCount <= 0 || remap == nil {
		return answer
	}
	return citationMarkerPattern.ReplaceAllStringFunc(answer, func(match string) string {
		sub := citationMarkerPattern.FindStringSubmatch(match)
		if len(sub) != 2 {
			return match
		}
		parts := strings.Split(sub[1], ",")
		kept := make([]string, 0, len(parts))
		changed := false
		for _, part := range parts {
			n, err := strconv.Atoi(strings.TrimSpace(part))
			if err != nil {
				kept = append(kept, strings.TrimSpace(part))
				continue
			}
			if n >= 1 && n <= oldCount {
				if mapped, ok := remap[n]; ok {
					kept = append(kept, strconv.Itoa(mapped))
					if mapped != n {
						changed = true
					}
				} else {
					changed = true
				}
				continue
			}
			kept = append(kept, strconv.Itoa(n))
		}
		if !changed {
			return match
		}
		if len(kept) == 0 {
			return ""
		}
		return "[" + strings.Join(kept, ", ") + "]"
	})
}

func finalizeSearchResponse(p searchParams, resp *Response) *Response {
	if resp == nil || len(resp.Citations) == 0 || (len(p.includeDomains) == 0 && len(p.excludeDomains) == 0) {
		return resp
	}
	kept, remap := FilterCitationsByDomains(resp.Citations, p.includeDomains, p.excludeDomains)
	if len(kept) != len(resp.Citations) {
		resp.Answer = RemapAnswerCitations(resp.Answer, len(resp.Citations), remap)
	}
	resp.Citations = kept
	return resp
}
