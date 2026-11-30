package models

import "time"

// ParseDateWindow resolves optional YYYY-MM-DD dates into a UTC window.
// to is exclusive and defaults to today (UTC midnight); from defaults to
// days before to.
func ParseDateWindow(from, to string, now time.Time, days int) (TimeWindow, error) {
	if days <= 0 {
		days = 7
	}
	end := now.UTC().Truncate(24 * time.Hour)
	if to != "" {
		t, err := time.Parse(time.DateOnly, to)
		if err != nil {
			return TimeWindow{}, NewValidationError("to", "must be a date in YYYY-MM-DD form")
		}
		end = t
	}
	start := end.AddDate(0, 0, -days)
	if from != "" {
		t, err := time.Parse(time.DateOnly, from)
		if err != nil {
			return TimeWindow{}, NewValidationError("from", "must be a date in YYYY-MM-DD form")
		}
		start = t
	}
	if !end.After(start) {
		return TimeWindow{}, NewValidationError("from", "must be before to")
	}
	return NewTimeWindow(start, end), nil
}
