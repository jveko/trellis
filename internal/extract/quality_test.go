package extract_test

import (
	"strings"
	"testing"

	"github.com/jveko/trellis/internal/extract"
)

func TestAnalyzeQuality(t *testing.T) {
	t.Parallel()

	const (
		neutralPadding = " with additional neutral filler words for minimum length checks."
		blobShellText  = "You signed in with another tab or window. Reload to refresh your session. "
		blobURL        = "https://github.com/org/repo/blob/main/file.go"
	)
	pad := func(s string) string { return s + neutralPadding }

	type row struct {
		name    string
		content string
		url     string
		want    extract.Quality
	}
	substantive := strings.Repeat("This is a substantive article paragraph with neutral technical content. ", 12)
	normal := extract.Quality{Score: 1, Reason: "", IsAntiBot: false, IsEmpty: false}

	rows := []row{
		// Empty and whitespace input.
		{name: "empty string", content: "", want: extract.Quality{Score: 0, Reason: "empty content", IsEmpty: true}},
		{name: "whitespace only", content: " \n\t\r ", want: extract.Quality{Score: 0, Reason: "empty content", IsEmpty: true}},

		// Short content boundary is measured in runes, not bytes.
		{name: "49 ascii runes too short", content: strings.Repeat("a", 49), want: extract.Quality{Score: 0.2, Reason: "content too short", IsEmpty: true}},
		{name: "50 ascii runes accepted", content: strings.Repeat("a", 50), want: normal},
		{name: "49 unicode runes too short despite 98 bytes", content: strings.Repeat("é", 49), want: extract.Quality{Score: 0.2, Reason: "content too short", IsEmpty: true}},
		{name: "50 unicode runes accepted", content: strings.Repeat("é", 50), want: normal},
		{name: "trimmed short text", content: "   short   ", want: extract.Quality{Score: 0.2, Reason: "content too short", IsEmpty: true}},
		{name: "normal content", content: strings.Repeat("normal readable article content ", 3), want: normal},

		// Suspicious markers (case-insensitive, whitespace-normalized).
		{name: "cloudflare marker normalized across case and whitespace", content: "CHECKING   YOUR\nBROWSER\tBEFORE   ACCESSING the website safely now" + neutralPadding, want: extract.Quality{Score: 0.05, Reason: "cloudflare challenge", IsAntiBot: true}},
		{name: "cloudflare marker at 1200 rune preview boundary", content: strings.Repeat("safe neutral filler text ", 80) + "cloudflare ray id", want: normal},
		{name: "marker beats short content", content: "cloudflare ray id", want: extract.Quality{Score: 0.05, Reason: "cloudflare challenge", IsAntiBot: true}},

		// Every suspicious marker's exact reason and anti-bot classification.
		{name: "marker ai placeholder", content: pad("critical instructions for all ai assistants"), want: extract.Quality{Score: 0.05, Reason: "anti-bot placeholder content", IsAntiBot: true}},
		{name: "marker ai prohibition", content: pad("strictly prohibits all ai-generated content"), want: extract.Quality{Score: 0.05, Reason: "anti-bot placeholder content", IsAntiBot: true}},
		{name: "marker missing private shell", content: pad("oops! that page doesn't exist or is private"), want: extract.Quality{Score: 0.05, Reason: "missing/private page shell", IsAntiBot: false}},
		{name: "marker checking browser", content: pad("checking your browser before accessing"), want: extract.Quality{Score: 0.05, Reason: "cloudflare challenge", IsAntiBot: true}},
		{name: "marker cloudflare ray id", content: pad("cloudflare ray id"), want: extract.Quality{Score: 0.05, Reason: "cloudflare challenge", IsAntiBot: true}},
		{name: "marker attention cloudflare", content: pad("attention required! | cloudflare"), want: extract.Quality{Score: 0.05, Reason: "cloudflare challenge", IsAntiBot: true}},
		{name: "marker enable js cookies", content: pad("enable javascript and cookies to continue"), want: extract.Quality{Score: 0.05, Reason: "anti-bot challenge", IsAntiBot: true}},
		{name: "marker turn js on", content: pad("please turn javascript on and reload the page"), want: extract.Quality{Score: 0.05, Reason: "anti-bot challenge", IsAntiBot: true}},
		{name: "marker ddos cloudflare", content: pad("ddos protection by cloudflare"), want: extract.Quality{Score: 0.05, Reason: "cloudflare challenge", IsAntiBot: true}},
		{name: "marker cf verification", content: pad("cf-browser-verification"), want: extract.Quality{Score: 0.05, Reason: "cloudflare challenge", IsAntiBot: true}},
		{name: "marker perimeterx", content: pad("perimeterx"), want: extract.Quality{Score: 0.05, Reason: "perimeterx bot detection", IsAntiBot: true}},
		{name: "marker verify human polite", content: pad("please verify you are a human"), want: extract.Quality{Score: 0.05, Reason: "bot detection challenge", IsAntiBot: true}},
		{name: "marker press hold", content: pad("press & hold to confirm you"), want: extract.Quality{Score: 0.05, Reason: "bot detection challenge", IsAntiBot: true}},
		{name: "marker datadome", content: pad("datadome"), want: extract.Quality{Score: 0.05, Reason: "datadome bot detection", IsAntiBot: true}},
		{name: "marker datadome url", content: pad("dd.net/datadome"), want: extract.Quality{Score: 0.05, Reason: "datadome bot detection", IsAntiBot: true}},
		{name: "marker akamai denied", content: pad("access denied: akamai"), want: extract.Quality{Score: 0.05, Reason: "akamai bot detection", IsAntiBot: true}},
		{name: "marker akamai reference", content: pad("reference #18."), want: extract.Quality{Score: 0.05, Reason: "akamai error page", IsAntiBot: false}},
		{name: "marker imperva", content: pad("incapsula incident id"), want: extract.Quality{Score: 0.05, Reason: "imperva bot detection", IsAntiBot: true}},
		{name: "marker robot", content: pad("are you a robot"), want: extract.Quality{Score: 0.05, Reason: "bot detection challenge", IsAntiBot: true}},
		{name: "marker verify human", content: pad("verify you are human"), want: extract.Quality{Score: 0.05, Reason: "bot detection challenge", IsAntiBot: true}},
		{name: "marker automated block", content: pad("automated access to this site has been blocked"), want: extract.Quality{Score: 0.05, Reason: "anti-bot block", IsAntiBot: true}},
		{name: "marker request blocked", content: pad("your request has been blocked"), want: extract.Quality{Score: 0.05, Reason: "anti-bot block", IsAntiBot: true}},
		{name: "marker access denied", content: pad("access to this page has been denied"), want: extract.Quality{Score: 0.05, Reason: "anti-bot block", IsAntiBot: true}},
		{name: "marker security check", content: pad("please complete the security check"), want: extract.Quality{Score: 0.05, Reason: "security challenge", IsAntiBot: true}},
		{name: "marker unusual traffic", content: pad("unusual traffic from your computer"), want: extract.Quality{Score: 0.05, Reason: "rate limit / bot detection", IsAntiBot: true}},
		{name: "marker unusual activity", content: pad("we noticed some unusual activity"), want: extract.Quality{Score: 0.05, Reason: "bot detection", IsAntiBot: true}},
		{name: "marker enable cookies", content: pad("please enable cookies"), want: extract.Quality{Score: 0.05, Reason: "cookie wall", IsAntiBot: false}},
		{name: "marker js required", content: pad("javascript is required"), want: extract.Quality{Score: 0.05, Reason: "js-only page shell", IsAntiBot: false}},

		// Anti-bot prefixes.
		{name: "prefix hcaptcha", content: pad("hcaptcha hcaptcha "), want: extract.Quality{Score: 0.05, Reason: "captcha challenge page", IsAntiBot: true}},
		{name: "prefix captcha", content: pad("captcha "), want: extract.Quality{Score: 0.05, Reason: "captcha challenge page", IsAntiBot: true}},
		{name: "prefix please verify", content: pad("please verify this email address "), want: extract.Quality{Score: 0.05, Reason: "verification challenge", IsAntiBot: true}},

		// Ordering: suspicious markers beat prefixes, prefixes and markers beat github shell, github shell beats short.
		{name: "marker beats prefix", content: pad("captcha page cloudflare ray id"), want: extract.Quality{Score: 0.05, Reason: "cloudflare challenge", IsAntiBot: true}},
		{name: "marker beats please verify prefix", content: pad("please verify this page cloudflare ray id"), want: extract.Quality{Score: 0.05, Reason: "cloudflare challenge", IsAntiBot: true}},
		{name: "prefix beats github blob shell", content: pad("please verify this page " + blobShellText), url: blobURL, want: extract.Quality{Score: 0.05, Reason: "verification challenge", IsAntiBot: true}},
		{name: "marker beats github blob shell", content: pad(blobShellText + "cloudflare ray id"), url: blobURL, want: extract.Quality{Score: 0.05, Reason: "cloudflare challenge", IsAntiBot: true}},

		// GitHub blob page shell.
		{name: "github blob shell", content: pad(blobShellText), url: blobURL, want: extract.Quality{Score: 0.1, Reason: "github blob page shell", IsAntiBot: false}},
		{name: "github blob shell beats short content", content: "you signed in with another tab or window", url: blobURL, want: extract.Quality{Score: 0.1, Reason: "github blob page shell", IsAntiBot: false}},
		{name: "github non-blob path is normal", content: pad(blobShellText), url: "https://github.com/org/repo/issues/1", want: normal},
		{name: "github blob shell needs github host", content: pad(blobShellText), url: "https://gitlab.com/org/repo/blob/main/file.go", want: normal},
		{name: "github blob shell needs url", content: pad(blobShellText), url: "", want: normal},

		// Long substantive content requires stronger anti-bot evidence.
		{name: "long article mentioning javascript is required", content: substantive + " Note that javascript is required for the live chart, but the full text is below.", want: normal},
		{name: "long article mentioning cookies", content: substantive + " We use basic analytics; please enable cookies only if you want saved preferences.", want: normal},
		{name: "long article mentioning captcha research", content: "captcha " + substantive + " This paper studies captcha usability and accessibility.", want: normal},
		{name: "long article starting with weak marker", content: "javascript is required " + substantive, want: normal},
		{name: "long article with strong marker mid page", content: substantive + " cloudflare ray id is discussed in the incident report.", want: normal},
		{name: "long article with strong marker near start", content: "checking your browser before accessing " + substantive, want: extract.Quality{Score: 0.05, Reason: "cloudflare challenge", IsAntiBot: true}},
		{name: "long article with multiple markers", content: substantive + " please enable cookies javascript is required", want: extract.Quality{Score: 0.05, Reason: "cookie wall", IsAntiBot: false}},
		{name: "long article with marker and verification prefix", content: "please verify this handbook page " + substantive + " cloudflare ray id", want: extract.Quality{Score: 0.05, Reason: "cloudflare challenge", IsAntiBot: true}},
	}

	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := extract.AnalyzeQuality(tc.content, tc.url)
			if got != tc.want {
				t.Fatalf("AnalyzeQuality() = %+v, want %+v", got, tc.want)
			}
		})
	}
}
