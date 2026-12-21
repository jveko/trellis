package exa

import (
	"testing"
	"time"
)

func TestTimeRangeMonthAndYearClampMonthEnd(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		timeRange string
		now       time.Time
		want      string
	}{
		{
			name:      "Mar 31 month clamps to Feb 28",
			timeRange: "month",
			now:       time.Date(2026, time.March, 31, 12, 34, 56, 789_000_000, time.UTC),
			want:      "2026-02-28T12:34:56.789Z",
		},
		{
			name:      "Mar 31 leap year month clamps to Feb 29",
			timeRange: "month",
			now:       time.Date(2024, time.March, 31, 12, 34, 56, 789_000_000, time.UTC),
			want:      "2024-02-29T12:34:56.789Z",
		},
		{
			name:      "May 31 month clamps to Apr 30",
			timeRange: "month",
			now:       time.Date(2026, time.May, 31, 8, 0, 0, 0, time.UTC),
			want:      "2026-04-30T08:00:00.000Z",
		},
		{
			name:      "Jan 15 month rolls back into previous year",
			timeRange: "month",
			now:       time.Date(2026, time.January, 15, 8, 0, 0, 0, time.UTC),
			want:      "2025-12-15T08:00:00.000Z",
		},
		{
			name:      "Feb 29 year clamps to Feb 28",
			timeRange: "year",
			now:       time.Date(2024, time.February, 29, 23, 59, 59, 0, time.UTC),
			want:      "2023-02-28T23:59:59.000Z",
		},
		{
			name:      "Feb 29 month clamps to Jan 29",
			timeRange: "month",
			now:       time.Date(2024, time.February, 29, 6, 7, 8, 9_000_000, time.UTC),
			want:      "2024-01-29T06:07:08.009Z",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := exaTimeRangeStart(tc.timeRange, tc.now)
			if got != tc.want {
				t.Fatalf("exaTimeRangeStart(%q, %s) = %q, want %q",
					tc.timeRange, tc.now.Format(time.RFC3339Nano), got, tc.want)
			}
		})
	}
}
