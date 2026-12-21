package native

import (
	"net"
	"net/http"
	"testing"
	"time"
)

func TestIsPublicIPRangesAndMalformedLengths(t *testing.T) {
	t.Parallel()
	public := []net.IP{
		net.ParseIP("8.8.8.8"),
		net.ParseIP("2001:4860:4860::8888"),
		net.ParseIP("2001:3::1"), // globally reachable IETF protocol assignment (AMT)
	}
	for _, ip := range public {
		if !isPublicIP(ip) {
			t.Fatalf("isPublicIP(%v) = false, want true", ip)
		}
	}
	blocked := []net.IP{
		net.ParseIP("::127.0.0.1"),
		net.ParseIP("fec0::1"),
		net.ParseIP("2001:2::1"),
		net.ParseIP("2001:10::1"),
		net.ParseIP("2001:20::1"),
		net.ParseIP("2001:5::1"), // non-global remainder of 2001::/23
		net.ParseIP("100:0:0:1::1"),
		net.ParseIP("3fff::1"),
		net.IP{1, 2, 3, 4, 5},
		net.IP{},
		nil,
	}
	for _, ip := range blocked {
		if isPublicIP(ip) {
			t.Fatalf("isPublicIP(%v) = true, want false", ip)
		}
	}
}

func TestParseRetryAfterCapsOverflowAndFarFutureDate(t *testing.T) {
	t.Parallel()
	farFuture := time.Now().Add(48 * time.Hour).UTC().Format(http.TimeFormat)
	tests := []struct {
		name  string
		value string
		want  time.Duration
	}{
		{name: "empty", value: "", want: 0},
		{name: "seconds", value: "5", want: 5 * time.Second},
		{name: "seconds capped at 24h", value: "100000", want: 24 * time.Hour},
		{name: "positive overflow capped at 24h", value: "999999999999999999999999", want: 24 * time.Hour},
		{name: "negative overflow ignored", value: "-999999999999999999999999", want: 0},
		{name: "far future HTTP date capped at 24h", value: farFuture, want: 24 * time.Hour},
		{name: "past HTTP date ignored", value: "Wed, 21 Oct 2015 07:28:00 GMT", want: 0},
		{name: "invalid", value: "bogus", want: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := parseRetryAfter(tc.value); got != tc.want {
				t.Fatalf("parseRetryAfter(%q) = %v, want %v", tc.value, got, tc.want)
			}
		})
	}
}
