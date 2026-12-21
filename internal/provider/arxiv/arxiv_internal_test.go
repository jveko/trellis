package arxiv

import (
	"testing"
	"time"
)

func TestTimeRangeWindowClampsMonthEndAndLeapDay(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		window   string
		now      time.Time
		wantFrom string
		wantTo   string
	}{
		{
			name:     "march 31 month window clamps to feb 28",
			window:   "month",
			now:      time.Date(2025, 3, 31, 12, 30, 0, 0, time.UTC),
			wantFrom: "2025-02-28",
			wantTo:   "2025-03-31",
		},
		{
			name:     "march 31 leap year month window clamps to feb 29",
			window:   "month",
			now:      time.Date(2024, 3, 31, 12, 30, 0, 0, time.UTC),
			wantFrom: "2024-02-29",
			wantTo:   "2024-03-31",
		},
		{
			name:     "leap day year window clamps to feb 28",
			window:   "year",
			now:      time.Date(2024, 2, 29, 8, 0, 0, 0, time.UTC),
			wantFrom: "2023-02-28",
			wantTo:   "2024-02-29",
		},
		{
			name:     "may 31 month window clamps to apr 30",
			window:   "month",
			now:      time.Date(2025, 5, 31, 0, 0, 0, 0, time.UTC),
			wantFrom: "2025-04-30",
			wantTo:   "2025-05-31",
		},
		{
			name:     "december 31 year window stays december 31",
			window:   "year",
			now:      time.Date(2024, 12, 31, 23, 59, 0, 0, time.UTC),
			wantFrom: "2023-12-31",
			wantTo:   "2024-12-31",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			from, to, ok := timeRangeWindow(tc.window, tc.now)
			if !ok {
				t.Fatalf("timeRangeWindow(%q) ok = false, want true", tc.window)
			}
			if from != tc.wantFrom || to != tc.wantTo {
				t.Fatalf("timeRangeWindow(%q) = (%q, %q), want (%q, %q)", tc.window, from, to, tc.wantFrom, tc.wantTo)
			}
		})
	}
}
