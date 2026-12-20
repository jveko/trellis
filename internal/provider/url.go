package provider

import (
	"errors"
	"net"
	"net/netip"
	"net/url"
	"strings"
)

// ValidateURL checks that raw is an absolute http(s) URL without credentials
// and returns it without a fragment, ready for fetching.
func ValidateURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("url must not be empty")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("invalid url")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("url scheme must be http or https")
	}
	if u.Host == "" {
		return "", errors.New("url must include a host")
	}
	if u.User != nil {
		return "", errors.New("url must not include credentials")
	}
	u.Fragment = ""
	u.RawFragment = ""
	return u.String(), nil
}

// NormalizeURL produces a canonical key for deduplicating search results. It
// lowercases scheme and host, drops default ports, fragments, trailing slashes,
// and common tracking parameters, and sorts query parameters.
func NormalizeURL(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if key, ok, handled := fastNormalizeURL(raw); handled {
		return key, ok
	}
	return normalizeURLParse(raw)
}

// normalizeURLParse is the general implementation for URLs containing
// percent-escapes, userinfo, or unusual characters. fastNormalizeURL must
// produce identical output whenever it handles a URL.
func normalizeURLParse(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	u.Scheme = scheme
	u.Fragment = ""
	u.RawFragment = ""
	u.RawPath = ""

	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", false
	}
	port := u.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	switch {
	case port != "":
		u.Host = net.JoinHostPort(host, port)
	case strings.Contains(host, ":"):
		u.Host = "[" + host + "]"
	default:
		u.Host = host
	}

	switch {
	case u.Path == "/":
		u.Path = ""
	case len(u.Path) > 1:
		u.Path = strings.TrimRight(u.Path, "/")
	}

	query := u.Query()
	for key := range query {
		if isTrackingKey(key) {
			query.Del(key)
		}
	}
	u.RawQuery = query.Encode()
	return u.String(), true
}

// fastNormalizeURL handles the common case of a simple http(s) URL with
// unreserved path/query characters and up to eight query parameters. It avoids
// net/url parsing and map allocations; anything unusual falls back to
// normalizeURLParse.
func fastNormalizeURL(raw string) (key string, ok bool, handled bool) {
	for i := range len(raw) {
		if c := raw[i]; c < 0x20 || c == 0x7f {
			return "", false, false
		}
	}
	var scheme, rest string
	switch {
	case len(raw) > 7 && strings.EqualFold(raw[:7], "http://"):
		scheme, rest = "http", raw[7:]
	case len(raw) > 8 && strings.EqualFold(raw[:8], "https://"):
		scheme, rest = "https", raw[8:]
	default:
		return "", false, false
	}

	end := strings.IndexAny(rest, "/?#")
	var authority, tail string
	if end < 0 {
		authority = rest
	} else {
		authority, tail = rest[:end], rest[end:]
	}
	if authority == "" || strings.ContainsRune(authority, '@') {
		return "", false, false
	}
	host, port, ipv6, valid := splitAuthority(authority)
	if !valid {
		return "", false, false
	}
	if ipv6 {
		addr, err := netip.ParseAddr(host)
		if err != nil || !addr.Is6() {
			return "", false, false
		}
	} else {
		for i := range len(host) {
			if !isUnreserved(host[i]) {
				return "", false, false
			}
		}
	}
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}

	pathEnd := strings.IndexAny(tail, "?#")
	var path, after string
	if pathEnd < 0 {
		path = tail
	} else {
		path, after = tail[:pathEnd], tail[pathEnd:]
	}
	if path != "" {
		if path[0] != '/' {
			return "", false, false
		}
		for i := range len(path) {
			if c := path[i]; !isUnreserved(c) && c != '/' {
				return "", false, false
			}
		}
		switch {
		case len(path) == 1:
			path = ""
		default:
			path = strings.TrimRight(path, "/")
		}
	}

	var segments [8]string
	segmentCount := 0
	if strings.HasPrefix(after, "?") {
		query := after[1:]
		if hash := strings.IndexByte(query, '#'); hash >= 0 {
			query = query[:hash]
		}
		for segment := range strings.SplitSeq(query, "&") {
			eq := strings.IndexByte(segment, '=')
			if eq <= 0 || strings.IndexByte(segment[eq+1:], '=') >= 0 {
				return "", false, false
			}
			validSegment := true
			for i := range len(segment) {
				c := segment[i]
				if !isUnreserved(c) && c != '=' {
					validSegment = false
					break
				}
			}
			if !validSegment {
				return "", false, false
			}
			if isTrackingKey(segment[:eq]) {
				continue
			}
			if segmentCount == len(segments) {
				return "", false, false
			}
			segments[segmentCount] = segment
			segmentCount++
		}
		for i := 1; i < segmentCount; i++ {
			for j := i; j > 0; j-- {
				left := segments[j-1][:strings.IndexByte(segments[j-1], '=')]
				right := segments[j][:strings.IndexByte(segments[j], '=')]
				if left <= right {
					break
				}
				segments[j-1], segments[j] = segments[j], segments[j-1]
			}
		}
	}

	var b strings.Builder
	b.Grow(len(raw))
	b.WriteString(scheme)
	b.WriteString("://")
	if ipv6 {
		b.WriteByte('[')
	}
	writeLowerASCII(&b, host)
	if ipv6 {
		b.WriteByte(']')
	}
	if port != "" {
		b.WriteByte(':')
		b.WriteString(port)
	}
	b.WriteString(path)
	if segmentCount > 0 {
		b.WriteByte('?')
		for i := range segmentCount {
			if i > 0 {
				b.WriteByte('&')
			}
			b.WriteString(segments[i])
		}
	}
	return b.String(), true, true
}

func splitAuthority(authority string) (host, port string, ipv6, ok bool) {
	if authority[0] == '[' {
		closeIdx := strings.IndexByte(authority, ']')
		if closeIdx <= 1 {
			return "", "", false, false
		}
		host = authority[1:closeIdx]
		rest := authority[closeIdx+1:]
		if rest != "" {
			if rest[0] != ':' || len(rest) == 1 {
				return "", "", false, false
			}
			port = rest[1:]
			if !allDigits(port) {
				return "", "", false, false
			}
		}
		return host, port, true, true
	}
	colon := strings.IndexByte(authority, ':')
	if colon < 0 {
		return authority, "", false, true
	}
	if strings.IndexByte(authority[colon+1:], ':') >= 0 {
		return "", "", false, false
	}
	host, port = authority[:colon], authority[colon+1:]
	if host == "" || port == "" || !allDigits(port) {
		return "", "", false, false
	}
	return host, port, false, true
}

func allDigits(s string) bool {
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return len(s) > 0
}

func isUnreserved(c byte) bool {
	return c >= 'a' && c <= 'z' ||
		c >= 'A' && c <= 'Z' ||
		c >= '0' && c <= '9' ||
		c == '-' || c == '.' || c == '_' || c == '~'
}

func writeLowerASCII(b *strings.Builder, s string) {
	start := 0
	for i := range len(s) {
		if c := s[i]; c >= 'A' && c <= 'Z' {
			if start < i {
				b.WriteString(s[start:i])
			}
			b.WriteByte(c + ('a' - 'A'))
			start = i + 1
		}
	}
	if start < len(s) {
		b.WriteString(s[start:])
	}
}

func isTrackingKey(key string) bool {
	if len(key) >= 4 && strings.EqualFold(key[:4], "utm_") {
		return true
	}
	return strings.EqualFold(key, "fbclid") ||
		strings.EqualFold(key, "gclid") ||
		strings.EqualFold(key, "dclid") ||
		strings.EqualFold(key, "msclkid") ||
		strings.EqualFold(key, "mc_cid") ||
		strings.EqualFold(key, "mc_eid") ||
		strings.EqualFold(key, "igshid") ||
		strings.EqualFold(key, "ref") ||
		strings.EqualFold(key, "ref_src") ||
		strings.EqualFold(key, "ref_url")
}
