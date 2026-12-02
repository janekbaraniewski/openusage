package report

import "time"

// CalendarDayStart returns the first instant of the given calendar date in loc.
// If the entire date was skipped, it returns the start of the next date.
func CalendarDayStart(day time.Time, loc *time.Location) time.Time {
	wall := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC)
	// Search the offset intervals that can contain local midnight, starting
	// before the earliest possible midnight. A transition can skip or repeat it.
	for at := wall.Add(-24 * time.Hour).In(loc); ; {
		_, offset := at.Zone()
		midnight := wall.Add(-time.Duration(offset) * time.Second).In(loc)
		if midnight.Before(at) {
			midnight = at
		}
		_, end := at.ZoneBounds()
		// Go's projected zone bounds can end at the probe on December 31
		// of a leap year. Use the offset at the probe if the bound stalls.
		if end.IsZero() || !end.After(at) || midnight.Before(end) {
			return midnight
		}
		at = end
	}
}
