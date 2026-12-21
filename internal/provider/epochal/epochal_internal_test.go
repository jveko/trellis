package epochal

import (
	"testing"
	"time"

	"github.com/jveko/trellis/internal/provider"
)

func TestTimeRangeMonthAndYearClampMonthEnd(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		timeRange string
		now       time.Time
		want      time.Time
	}{
		{
			name:      "Mar 31 month clamps to Feb 28",
			timeRange: "month",
			now:       time.Date(2026, time.March, 31, 12, 34, 56, 789, time.UTC),
			want:      time.Date(2026, time.February, 28, 12, 34, 56, 789, time.UTC),
		},
		{
			name:      "Mar 31 leap year month clamps to Feb 29",
			timeRange: "month",
			now:       time.Date(2024, time.March, 31, 12, 34, 56, 789, time.UTC),
			want:      time.Date(2024, time.February, 29, 12, 34, 56, 789, time.UTC),
		},
		{
			name:      "May 31 month clamps to Apr 30",
			timeRange: "month",
			now:       time.Date(2026, time.May, 31, 8, 0, 0, 0, time.UTC),
			want:      time.Date(2026, time.April, 30, 8, 0, 0, 0, time.UTC),
		},
		{
			name:      "Jan 15 month rolls back into previous year",
			timeRange: "month",
			now:       time.Date(2026, time.January, 15, 8, 0, 0, 0, time.UTC),
			want:      time.Date(2025, time.December, 15, 8, 0, 0, 0, time.UTC),
		},
		{
			name:      "Feb 29 year clamps to Feb 28",
			timeRange: "year",
			now:       time.Date(2024, time.February, 29, 23, 59, 59, 0, time.UTC),
			want:      time.Date(2023, time.February, 28, 23, 59, 59, 0, time.UTC),
		},
		{
			name:      "Feb 29 month clamps to Jan 29",
			timeRange: "month",
			now:       time.Date(2024, time.February, 29, 6, 7, 8, 9, time.UTC),
			want:      time.Date(2024, time.January, 29, 6, 7, 8, 9, time.UTC),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := epochalTimeRangeStart(tc.timeRange, tc.now)
			if !ok {
				t.Fatalf("epochalTimeRangeStart(%q) ok = false, want true", tc.timeRange)
			}
			if !got.Equal(tc.want) || got.Location() != tc.want.Location() {
				t.Fatalf("epochalTimeRangeStart(%q, %s) = %s, want %s",
					tc.timeRange, tc.now.Format(time.RFC3339Nano), got.Format(time.RFC3339Nano), tc.want.Format(time.RFC3339Nano))
			}
		})
	}
}

func TestPublishedBoundsMonthEndUsesClampedWindow(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, time.March, 31, 12, 0, 0, 0, time.UTC)
	after, before := epochalPublishedBounds(provider.SearchQuery{TimeRange: "month"}, now)
	if after != "2026-02-28T12:00:00Z" || before != "2026-03-31T12:00:00Z" {
		t.Fatalf("published bounds = %q/%q, want 2026-02-28T12:00:00Z/2026-03-31T12:00:00Z", after, before)
	}
}
