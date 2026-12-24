package app

import (
	"strings"
	"testing"
)

func TestSanitizeHealthLastError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "empty", raw: "  ", want: ""},
		{name: "plain", raw: "page HTTP 404: Page not found.", want: "page HTTP 404: Page not found."},
		{
			name: "drops provider detail html",
			raw:  "HTTP 404 provider endpoint or resource not found (provider detail: <!doctype html><title>Example Domain</title>)",
			want: "HTTP 404 provider endpoint or resource not found",
		},
		{
			name: "strips remaining tags and collapses whitespace",
			raw:  "provider error <b>blocked</b>   by\tpolicy",
			want: "provider error blocked by policy",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := sanitizeHealthLastError(tc.raw)
			if got != tc.want {
				t.Fatalf("sanitizeHealthLastError(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}

	long := sanitizeHealthLastError(strings.Repeat("x", 400))
	if runes := len([]rune(long)); runes > maxHealthLastErrorRunes || !strings.HasSuffix(long, "…") {
		t.Fatalf("long sanitized error length=%d suffix=%q, want <= %d with ellipsis", runes, long[len(long)-1:], maxHealthLastErrorRunes)
	}
	if strings.Contains(long, "<") {
		t.Fatalf("sanitized error still contains tag marker: %q", long)
	}
}
