package rules

import (
	"context"
	"time"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// facilityToday is the day it is now at the facility, in its timezone, by
// the service's clock. Agreement and seat terms are read against it.
func facilityToday(q *database.Queries, facility uint) (models.Date, error) {
	tz, err := q.FacilityTimezone(facility)
	if err != nil {
		return models.Date{}, err
	}
	return models.TodayIn(models.Location(tz), time.Now()), nil
}

// FacilityToday is facilityToday outside a transaction.
func FacilityToday(ctx context.Context, db *database.DB, facility uint) (models.Date, error) {
	return facilityToday(db.Read(ctx), facility)
}

// TodayAcross is the earliest and the latest day it is now across the
// facilities, for an agreement that covers them all: it has started
// somewhere once it starts by the latest, and ended everywhere once it ends
// by the earliest. With no facilities both are today in UTC.
func TodayAcross(ctx context.Context, db *database.DB, facilities []uint) (earliest, latest models.Date, err error) {
	now := time.Now()
	earliest = models.TodayIn(time.UTC, now)
	latest = earliest
	if len(facilities) == 0 {
		return earliest, latest, nil
	}
	zones, err := db.FacilityTimezones(ctx, facilities)
	if err != nil {
		return earliest, latest, err
	}
	for i, tz := range zones {
		day := models.TodayIn(models.Location(tz), now)
		if i == 0 || day.Before(earliest.Time) {
			earliest = day
		}
		if i == 0 || day.After(latest.Time) {
			latest = day
		}
	}
	return earliest, latest, nil
}
