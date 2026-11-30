package main

import (
	"testing"
	"time"
)

func TestParseReportDate_UsesCalendarDayBounds(t *testing.T) {
	tests := []struct {
		name  string
		zone  string
		date  string
		start string
		hours time.Duration
	}{
		{"ordinary day", "America/Chicago", "2026-05-31", "00:00:00", 24},
		{"spring forward", "America/Chicago", "2026-03-08", "00:00:00", 23},
		{"fall back", "America/Chicago", "2026-11-01", "00:00:00", 25},
		{"before skipped midnight", "America/Santiago", "2026-09-05", "00:00:00", 24},
		{"skipped midnight", "America/Santiago", "2026-09-06", "01:00:00", 23},
		{"repeated midnight", "America/Havana", "2026-11-01", "00:00:00", 25},
		{"leap year end", "Africa/Cairo", "2024-12-31", "00:00:00", 24},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			loc, err := time.LoadLocation(tt.zone)
			if err != nil {
				t.Fatal(err)
			}
			start, err := parseReportDate(tt.date, false, loc)
			if err != nil {
				t.Fatal(err)
			}
			end, err := parseReportDate(tt.date, true, loc)
			if err != nil {
				t.Fatal(err)
			}
			if got, want := start.Format(time.DateTime), tt.date+" "+tt.start; got != want {
				t.Errorf("start = %s, want %s", got, want)
			}
			if got := end.Format(time.DateTime); got != tt.date+" 23:59:59" {
				t.Errorf("end = %s, want end of %s", got, tt.date)
			}
			if span := end.Sub(start) + time.Nanosecond; span != tt.hours*time.Hour {
				t.Errorf("day length = %v, want %v", span, tt.hours*time.Hour)
			}
		})
	}
}
