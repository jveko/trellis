package native

import (
	"net"
	"testing"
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
