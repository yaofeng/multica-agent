package web

import (
	"testing"
	"time"
)

func TestFormatAdminTime(t *testing.T) {
	utcNow := time.Date(2026, 12, 23, 8, 30, 0, 0, time.UTC)
	shanghai := time.FixedZone("CST", 8*60*60)
	shanghaiNow := utcNow.In(shanghai)
	newYork, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("load DST timezone: %v", err)
	}
	tests := []struct {
		name     string
		value    string
		now      time.Time
		display  string
		title    string
		datetime string
	}{
		{
			name:     "same year in UTC",
			value:    "2026-12-23T09:35:00Z",
			now:      utcNow,
			display:  "12-23 09:35",
			title:    "2026-12-23 09:35:00 UTC",
			datetime: "2026-12-23T09:35:00Z",
		},
		{
			name:     "uses service timezone",
			value:    "2026-12-23T00:30:00Z",
			now:      shanghaiNow,
			display:  "12-23 08:30",
			title:    "2026-12-23 08:30:00 CST",
			datetime: "2026-12-23T08:30:00+08:00",
		},
		{
			name:     "input offset is converted to service timezone",
			value:    "2026-12-23T17:35:00+08:00",
			now:      utcNow,
			display:  "12-23 09:35",
			title:    "2026-12-23 09:35:00 UTC",
			datetime: "2026-12-23T09:35:00Z",
		},
		{
			name:     "service timezone with DST",
			value:    "2026-07-01T12:30:00Z",
			now:      time.Date(2026, 12, 23, 3, 30, 0, 0, newYork),
			display:  "07-01 08:30",
			title:    "2026-07-01 08:30:00 EDT",
			datetime: "2026-07-01T08:30:00-04:00",
		},
		{
			name:     "different year keeps year",
			value:    "2025-12-31T23:59:00Z",
			now:      utcNow,
			display:  "2025-12-31 23:59",
			title:    "2025-12-31 23:59:00 UTC",
			datetime: "2025-12-31T23:59:00Z",
		},
		{
			name:     "cross-year instant uses service local year",
			value:    "2026-12-31T23:30:00Z",
			now:      time.Date(2027, 1, 1, 8, 0, 0, 0, shanghai),
			display:  "01-01 07:30",
			title:    "2027-01-01 07:30:00 CST",
			datetime: "2027-01-01T07:30:00+08:00",
		},
		{
			name:     "fractional seconds",
			value:    "2026-01-02T03:04:05.123456789Z",
			now:      utcNow,
			display:  "01-02 03:04",
			title:    "2026-01-02 03:04:05 UTC",
			datetime: "2026-01-02T03:04:05Z",
		},
		{
			name:    "unparseable verbatim",
			value:   "刚刚",
			now:     utcNow,
			display: "刚刚",
			title:   "刚刚",
		},
		{
			name:  "empty",
			value: "  ",
			now:   utcNow,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := formatAdminTime(tc.value, tc.now)
			if got.Display != tc.display || got.Title != tc.title || got.Datetime != tc.datetime {
				t.Fatalf("formatAdminTime(%q, %v) = %+v, want display=%q title=%q datetime=%q", tc.value, tc.now, got, tc.display, tc.title, tc.datetime)
			}
		})
	}
}
