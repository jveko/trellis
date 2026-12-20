package provider

import (
	"fmt"
	"testing"
)

func TestFastNormalizeURLDifferential(t *testing.T) {
	t.Parallel()

	// URLs where the fast path is expected to handle the input.
	handledSimple := []string{
		"http://example.com",
		"HTTP://Example.COM",
		"https://example.com/",
		"HTTPS://Example.COM:443/Path/?b=2&a=1",
		"http://example.com:80/",
		"http://example.com:080/",
		"http://example.com:8080/a/b/",
		"http://example.com/a//b//",
		"https://example.com/a#frag",
		"https://example.com/a?x=1#frag",
		"https://example.com/#frag?x=1",
		"https://example.com/a?y=1#frag&x=2",
		"https://example.com?b=2&a=1",
		"https://example.com/#frag",
		"https://[::1]/",
		"https://[::1]:443/",
		"http://[2001:DB8::1]:80/a/",
		"https://[2001:db8::1]:8443/x",
		"https://[::ffff:192.0.2.1]/",
		"https://example.com/?utm_source=x&b=2&a=1",
		"https://example.com/?UTM_Medium=m&utm_campaign=c&FbClId=f&GCLID=g&Ref=r&ref_src=s&ref_url=u&mc_cid=1&mc_eid=2&igshid=i&keep=yes",
		"https://example.com/?b=2&a=1&c=3",
		"https://example.com/?a=2&b=1&a=1&a=3",
		"https://example.com/?a=1&b=2&c=3&d=4&e=5&f=6&g=7&h=8",
		"https://example.com/?utm_source=t&a=1&b=2&c=3&d=4&e=5&f=6&g=7&h=8",
		"https://example.com/a-b_c.d~e",
		"https://example.com/?a=",
		"http://exa_mple.com/",
		"http://exa~mple.com/",
	}

	// URLs where the fast path must fall back to normalizeURLParse.
	fallbackTricky := []string{
		"https://example.com/a%20b",
		"https://example.com/a%2Fb",
		"https://example.com/%E2%9C%93",
		"https://example.com/?q=a%20b",
		"https://example.com/?q=%2F",
		"https://example.com/?q=a+b",
		"https://example.com/?flag",
		"https://example.com/?a=1&flag",
		"https://example.com/?a=b=c",
		"https://example.com/?a=1&&b=2",
		"https://example.com/?a=1&",
		"https://example.com/?&a=1",
		"https://example.com/?=x",
		"https://user@example.com/path",
		"https://user:pass@example.com/path",
		"https://example.com/a b",
		"https://example.com/?q=a b",
		"https://example.com/a\tb",
		"https://example.com/a\x01b",
		"https://example.com/a\x7fb",
		"ftp://example.com/x",
		"ws://example.com/x",
		"mailto:user@example.com",
		"javascript:alert(1)",
		"",
		"/relative/path",
		"example.com/path",
		"//example.com/path",
		"://bad",
		"http://[::1",
		"http://[::1]:bad/",
		"http://[::gg::1]/",
		"http://[::1]:/",
		"https://example.com:abc/",
		"https://example.com/a:b",
		"https://münich.example/",
		"http://:80",
		"http://:80/",
		"https:///path",
		"http://",
		"https://",
		"http:///",
		"http://example.com:/a",
		"http://example.com:/",
		"https://example.com/?a=1&b=2&c=3&d=4&e=5&f=6&g=7&h=8&i=9",
		"http://example.com?",
	}

	// Extra tricky inputs whose handled status is not assumed, but whose
	// fast/slow results must still agree whenever the fast path handles them.
	extraCorpus := []string{
		"https://example.com/a?b=1#frag",
		"https://example.com/a?#frag",
		"http://example.com:443/",
		"https://example.com:80/",
		"http://[abc]/",
		"http://[127.0.0.1]/",
		"http://[::ffff:999.1.1.1]/",
		"https://[fe80::1%25eth0]/",
		"http://[::]/",
		"http://example.com/a/../b",
		"http://example.com/a/./b",
		"http://example.com/a?b=1&utm_source=x",
		"http://example.com/a?utm_source=x&b=1",
		"http://example.com/a?b=1&c=2&a=3&b=4",
		"http://example.com#frag",
		"http://example.com?x=1#y=2",
		"http://example.com/a?b=1#",
		"http://example.com/a?b=1#frag#more",
		"http://example.com/a\\b",
		"http://example.com:0/",
	}

	for _, raw := range handledSimple {
		if _, _, handled := fastNormalizeURL(raw); !handled {
			t.Errorf("fastNormalizeURL(%q) handled = false, want true", raw)
		}
	}
	for _, raw := range fallbackTricky {
		if _, _, handled := fastNormalizeURL(raw); handled {
			t.Errorf("fastNormalizeURL(%q) handled = true, want false (fallback required)", raw)
		}
	}

	corpus := make([]string, 0, len(handledSimple)+len(fallbackTricky)+len(extraCorpus))
	corpus = append(corpus, handledSimple...)
	corpus = append(corpus, fallbackTricky...)
	corpus = append(corpus, extraCorpus...)

	for i, raw := range corpus {
		t.Run(fmt.Sprintf("case_%03d", i), func(t *testing.T) {
			fastKey, fastOK, handled := fastNormalizeURL(raw)
			slowKey, slowOK := normalizeURLParse(raw)

			if handled {
				if fastOK != slowOK {
					t.Errorf("fastNormalizeURL(%q): fastOK=%v slowOK=%v (fastKey=%q slowKey=%q); handled path must agree",
						raw, fastOK, slowOK, fastKey, slowKey)
				}
				if fastOK && fastKey != slowKey {
					t.Errorf("fastNormalizeURL(%q) = %q, normalizeURLParse = %q", raw, fastKey, slowKey)
				}
			} else {
				gotKey, gotOK := NormalizeURL(raw)
				if gotOK != slowOK || gotKey != slowKey {
					t.Errorf("NormalizeURL(%q) = (%q, %v), normalizeURLParse = (%q, %v) for non-handled fallback",
						raw, gotKey, gotOK, slowKey, slowOK)
				}
			}

			normKey, normOK := NormalizeURL(raw)
			if handled {
				if normOK != fastOK || normKey != fastKey {
					t.Errorf("NormalizeURL(%q) = (%q, %v), fastNormalizeURL = (%q, %v)",
						raw, normKey, normOK, fastKey, fastOK)
				}
			}
			if normOK {
				againKey, againOK := NormalizeURL(normKey)
				if !againOK || againKey != normKey {
					t.Errorf("NormalizeURL not idempotent for %q: first=%q, second=(%q, %v)",
						raw, normKey, againKey, againOK)
				}
			}
		})
	}
}

func TestFastNormalizeURLGeneratedSeeds(t *testing.T) {
	t.Parallel()
	schemes := []string{"http", "HTTP", "https", "HTTPS"}
	hosts := []string{"example.com", "Example.COM", "sub.domain.test", "[2001:db8::1]"}
	ports := []string{"", "", ":80", ":443", ":8080"}
	paths := []string{"", "/", "/a", "/a/", "/a/b//"}
	queries := []string{
		"",
		"#frag",
		"?a=1",
		"#frag?x=1",
		"?b=2&a=1",
		"?a=2&a=1&b=3",
		"?utm_source=x&ref=y&keep=1",
		"?a=1&b=2&c=3&d=4&e=5&f=6&g=7&h=8",
		"?x=1#frag",
	}

	cases := 0
	handledCount := 0
	for _, scheme := range schemes {
		for _, host := range hosts {
			for _, port := range ports {
				for _, path := range paths {
					for _, query := range queries {
						raw := scheme + "://" + host + port + path + query
						cases++
						fastKey, fastOK, handled := fastNormalizeURL(raw)
						slowKey, slowOK := normalizeURLParse(raw)
						if handled {
							handledCount++
							if fastOK != slowOK {
								t.Fatalf("fastNormalizeURL(%q): fastOK=%v slowOK=%v", raw, fastOK, slowOK)
							}
							if fastOK && fastKey != slowKey {
								t.Fatalf("fastNormalizeURL(%q) = %q, normalizeURLParse = %q", raw, fastKey, slowKey)
							}
						} else {
							gotKey, gotOK := NormalizeURL(raw)
							if gotOK != slowOK || gotKey != slowKey {
								t.Fatalf("NormalizeURL(%q) = (%q, %v), normalizeURLParse = (%q, %v)",
									raw, gotKey, gotOK, slowKey, slowOK)
							}
						}
						normKey, normOK := NormalizeURL(raw)
						if normOK {
							againKey, againOK := NormalizeURL(normKey)
							if !againOK || againKey != normKey {
								t.Fatalf("NormalizeURL not idempotent for %q: first=%q second=(%q, %v)",
									raw, normKey, againKey, againOK)
							}
						}
					}
				}
			}
		}
	}
	if cases == 0 || handledCount == 0 {
		t.Fatalf("generated cases=%d handled=%d, want non-zero coverage", cases, handledCount)
	}
}
