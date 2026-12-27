package store

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"time"

	// Hosts without a zoneinfo database (Windows, slim containers) still resolve names.
	_ "time/tzdata"
)

const settingTimezone = "timezone"

// timezoneSubquery lets key lookups read the setting without a query of its own.
const timezoneSubquery = "(SELECT value FROM plugin_settings WHERE key = '" + settingTimezone + "')"

// zones caches loaded locations: Reserve resolves one on every request.
var zones sync.Map

// loadZone resolves an IANA name. "" and "Local" would follow the host, so they
// are not zone names here.
func loadZone(name string) (*time.Location, error) {
	if cached, ok := zones.Load(name); ok {
		return cached.(*time.Location), nil
	}
	if name == "" || name == "Local" {
		return nil, fmt.Errorf("unknown time zone %q", name)
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, err
	}
	zones.Store(name, loc)
	return loc, nil
}

// parseTimezone reads a missing or invalid value as unset UTC, so a bad value
// never disables a limit.
func parseTimezone(raw sql.NullString) (string, *time.Location) {
	loc, err := loadZone(raw.String)
	if !raw.Valid || err != nil {
		return "", time.UTC
	}
	return raw.String, loc
}

// Timezone returns the configured zone. The name is empty when none is set, and
// the location is then UTC.
func (s *Store) Timezone(ctx context.Context) (string, *time.Location, error) {
	value, ok, err := pluginSetting(ctx, s.db, settingTimezone)
	if err != nil {
		return "", time.UTC, err
	}
	name, loc := parseTimezone(sql.NullString{String: value, Valid: ok})
	return name, loc, nil
}

// SetTimezone stores an IANA zone name; an empty name unsets it.
func (s *Store) SetTimezone(ctx context.Context, name string) error {
	if name != "" {
		if _, err := loadZone(name); err != nil {
			return fmt.Errorf("%w: unknown time zone %q", ErrInvalidArgument, name)
		}
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO plugin_settings(key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, settingTimezone, name)
	if err != nil {
		return fmt.Errorf("set timezone: %w", err)
	}
	return nil
}

// CalendarDayStart returns the start of the day daysBack days before today in
// the configured zone, with that zone's name (empty, meaning UTC, when unset).
func (s *Store) CalendarDayStart(ctx context.Context, now time.Time, daysBack int) (time.Time, string, error) {
	name, loc, err := s.Timezone(ctx)
	if err != nil {
		return time.Time{}, "", err
	}
	local := now.In(loc)
	return dateStart(local.Year(), local.Month(), local.Day()-daysBack, loc).UTC(), name, nil
}

// dateStart returns the first instant of a calendar date; out-of-range days and
// months normalize as in time.Date. time.Date alone is not enough: a skipped
// midnight can come back as 23:00 of the previous day, and a repeated one as
// either occurrence.
func dateStart(year int, month time.Month, day int, loc *time.Location) time.Time {
	midnight := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	// The offsets in force well before and after cover any transition near midnight.
	atOffsetOf := func(probe time.Time) time.Time {
		_, offset := probe.In(loc).Zone()
		return midnight.Add(-time.Duration(offset) * time.Second).In(loc)
	}
	before := atOffsetOf(midnight.Add(-36 * time.Hour))
	after := atOffsetOf(midnight.Add(36 * time.Hour))
	isMidnight := func(at time.Time) bool {
		y, m, d := at.Date()
		hour, minute, second := at.Clock()
		return y == midnight.Year() && m == midnight.Month() && d == midnight.Day() && hour == 0 && minute == 0 && second == 0
	}
	first, second := before, after
	if second.Before(first) {
		first, second = second, first
	}
	if isMidnight(first) {
		return first
	}
	if isMidnight(second) {
		return second
	}
	// Midnight was skipped: the date begins at the transition that skipped it.
	if start, _ := before.ZoneBounds(); !start.IsZero() {
		return start
	}
	return before
}

func dayStartIn(nowUnixMilli int64, loc *time.Location) int64 {
	now := time.UnixMilli(nowUnixMilli).In(loc)
	return dateStart(now.Year(), now.Month(), now.Day(), loc).UnixMilli()
}

func weekStartIn(nowUnixMilli int64, startDay time.Weekday, loc *time.Location) int64 {
	now := time.UnixMilli(nowUnixMilli).In(loc)
	daysSinceStart := (int(now.Weekday()) - int(startDay) + 7) % 7
	return dateStart(now.Year(), now.Month(), now.Day()-daysSinceStart, loc).UnixMilli()
}

func monthStartIn(nowUnixMilli int64, loc *time.Location) int64 {
	now := time.UnixMilli(nowUnixMilli).In(loc)
	return dateStart(now.Year(), now.Month(), 1, loc).UnixMilli()
}
