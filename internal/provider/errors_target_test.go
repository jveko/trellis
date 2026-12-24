package provider_test

import (
	"strings"
	"testing"

	"github.com/jveko/trellis/internal/provider"
)

func TestClassifyTargetStatusErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		status     int
		retryable  bool
		wantCode   provider.ErrorCode
		wantRetry  bool
		wantHint   string
		wantDetail bool
	}{
		{name: "target 404", status: 404, wantCode: provider.ErrorCodeNotFound, wantHint: "verify the URL"},
		{name: "target 410", status: 410, wantCode: provider.ErrorCodeNotFound, wantHint: "no longer available"},
		{name: "target 403", status: 403, wantCode: provider.ErrorCodeInvalidRequest, wantHint: "denied access"},
		{name: "target 500", status: 500, wantCode: provider.ErrorCodeUpstreamUnavailable, wantHint: "use another extraction provider"},
		{name: "target 429 retryable", status: 429, retryable: true, wantCode: provider.ErrorCodeRateLimited, wantRetry: true, wantHint: "retry later"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := &provider.HTTPError{
				Provider:     "native",
				Status:       tc.status,
				Body:         "<!doctype html><title>secret upstream body</title>",
				Retryable:    tc.retryable,
				TargetStatus: tc.status,
			}
			info := provider.ClassifyError(err)
			if info.Code != tc.wantCode || info.Retryable != tc.wantRetry || info.StatusCode != tc.status {
				t.Fatalf("ClassifyError() = %+v, want code=%s retryable=%v status=%d", info, tc.wantCode, tc.wantRetry, tc.status)
			}
			if !strings.Contains(info.Message, "target returned HTTP "+itoa(tc.status)) {
				t.Fatalf("message = %q, want target HTTP status", info.Message)
			}
			if !strings.Contains(info.Hint, tc.wantHint) {
				t.Fatalf("hint = %q, want substring %q", info.Hint, tc.wantHint)
			}
			if info.Detail != "" || strings.Contains(info.ErrorText(), "secret upstream body") {
				t.Fatalf("target body leaked into error: info=%+v text=%q", info, info.ErrorText())
			}
		})
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
