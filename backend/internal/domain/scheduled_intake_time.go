package domain

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// ParseScheduledIntakeNotBefore accepts RFC3339, or a local date and time with an explicit
// IANA zone. Round up to storage precision so admission never moves earlier.
func ParseScheduledIntakeNotBefore(raw, timeZone string) (time.Time, error) {
	value := strings.TrimSpace(raw)
	var instant time.Time
	if strings.TrimSpace(timeZone) == "" {
		var err error
		instant, err = time.Parse(time.RFC3339, value)
		if err != nil {
			return time.Time{}, fmt.Errorf("invalid notBefore %q: must be RFC3339 with timezone offset (e.g. 2026-12-02T07:00:00+11:00)", raw)
		}
	} else {
		var err error
		instant, err = parseLocalTime(value, strings.TrimSpace(timeZone))
		if err != nil {
			return time.Time{}, err
		}
	}
	instant = instant.UTC()
	if rem := instant.Nanosecond() % int(time.Millisecond); rem != 0 {
		instant = instant.Add(time.Millisecond - time.Duration(rem))
	}
	return instant, nil
}

func parseLocalTime(value, zone string) (time.Time, error) {
	loc, err := time.LoadLocation(zone)
	if err != nil || zone == "Local" {
		return time.Time{}, fmt.Errorf("invalid IANA time zone %q (e.g. Australia/Sydney)", zone)
	}
	wall, err := time.Parse("2006-01-02T15:04:05", value)
	if err != nil {
		wall, err = time.Parse("2006-01-02T15:04", value)
		if err != nil {
			return time.Time{}, errors.New("with an IANA time zone, use a local notBefore like 2026-12-02T07:00 without an offset")
		}
	}
	// Try each zone offset surrounding the wall time. A clock change can
	// produce zero or two distinct matching instants.
	var match time.Time
	limit := wall.Add(24 * time.Hour)
	for probe := wall.Add(-24 * time.Hour).In(loc); probe.Before(limit); {
		_, offset := probe.Zone()
		candidate := wall.Add(-time.Duration(offset) * time.Second).In(loc)
		_, actualOffset := candidate.Zone()
		if offset == actualOffset {
			if !match.IsZero() && !candidate.Equal(match) {
				return time.Time{}, errors.New("notBefore is ambiguous in that time zone; use RFC3339 with an explicit offset")
			}
			match = candidate
		}
		_, end := probe.ZoneBounds()
		if end.IsZero() {
			break
		}
		probe = end.In(loc)
	}
	if match.IsZero() {
		return time.Time{}, errors.New("notBefore does not exist in that time zone; choose a time outside the clock change")
	}
	return match, nil
}
