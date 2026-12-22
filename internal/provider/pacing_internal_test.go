package provider

import "testing"

func TestScalePacingPolicyByKeyCount(t *testing.T) {
	t.Parallel()
	base := pacingPolicy{ratePerSec: 10, burst: 10, concurrency: 8}

	tests := []struct {
		name      string
		keys      int
		wantRate  float64
		wantBurst float64
		wantConc  int
	}{
		{name: "zero keys leaves policy unchanged", keys: 0, wantRate: 10, wantBurst: 10, wantConc: 8},
		{name: "single key leaves policy unchanged", keys: 1, wantRate: 10, wantBurst: 10, wantConc: 8},
		{name: "four keys scales x4", keys: 4, wantRate: 40, wantBurst: 40, wantConc: 32},
		{name: "large pool clamps scale and concurrency", keys: 100, wantRate: 80, wantBurst: 80, wantConc: 64},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := scalePacingPolicy(base, tc.keys)
			if got.ratePerSec != tc.wantRate || got.burst != tc.wantBurst || got.concurrency != tc.wantConc {
				t.Fatalf("scalePacingPolicy(keys=%d) = %+v, want rate=%v burst=%v concurrency=%d",
					tc.keys, got, tc.wantRate, tc.wantBurst, tc.wantConc)
			}
		})
	}
}
