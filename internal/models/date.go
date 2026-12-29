package models

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"time"
)

const dateLayout = "2006-01-02"

// Date is a calendar day with no time of day, such as the day an agreement
// starts. It's stored in a date column and sent as YYYY-MM-DD. Each facility
// reads it in its own timezone, so one agreement covers the same days at
// institutions in different timezones.
type Date struct{ time.Time }

// DateOf is the day t falls on where t is.
func DateOf(t time.Time) Date {
	return Date{time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)}
}

// ParseDate reads YYYY-MM-DD. A full timestamp, as older pages send, is read
// as its day in UTC, the day the page meant.
func ParseDate(s string) (Date, error) {
	if t, err := time.Parse(dateLayout, s); err == nil {
		return Date{t}, nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return Date{}, fmt.Errorf("date %q is not YYYY-MM-DD", s)
	}
	return DateOf(t.UTC()), nil
}

// Location is a facility's timezone, or UTC when it isn't one Go knows.
func Location(timezone string) *time.Location {
	loc, err := time.LoadLocation(timezone)
	if err != nil || timezone == "" {
		return time.UTC
	}
	return loc
}

// TodayIn is the day it is at now in loc.
func TodayIn(loc *time.Location, now time.Time) Date {
	return DateOf(now.In(loc))
}

// InTerm reports whether today falls in a term from starts up to, but not
// including, ends. A missing end leaves the term open.
func InTerm(starts, ends *Date, today Date) bool {
	return (starts == nil || !today.Before(starts.Time)) && (ends == nil || today.Before(ends.Time))
}

// SameDate reports whether a and b are both unset or the same day.
func SameDate(a, b *Date) bool {
	return a == nil && b == nil || a != nil && b != nil && a.Equal(b.Time)
}

func (d Date) String() string { return d.Format(dateLayout) }

func (d Date) MarshalJSON() ([]byte, error) { return json.Marshal(d.String()) }

func (d *Date) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	parsed, err := ParseDate(s)
	if err != nil {
		return err
	}
	*d = parsed
	return nil
}

func (d *Date) Scan(v any) error {
	switch v := v.(type) {
	case time.Time:
		*d = DateOf(v)
		return nil
	case string:
		parsed, err := ParseDate(v)
		*d = parsed
		return err
	case []byte:
		parsed, err := ParseDate(string(v))
		*d = parsed
		return err
	}
	return fmt.Errorf("can't read %T as a date", v)
}

func (d Date) Value() (driver.Value, error) { return d.String(), nil }
