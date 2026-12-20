package provider

import "strings"

// Truncate cuts s to at most maxChars Unicode code points without splitting a
// rune. It reports whether anything was removed.
func Truncate(s string, maxChars int) (string, bool) {
	if maxChars <= 0 {
		return s, false
	}
	count := 0
	for i := range s {
		if count == maxChars {
			return strings.TrimRight(s[:i], " \t\r\n"), true
		}
		count++
	}
	return s, false
}
