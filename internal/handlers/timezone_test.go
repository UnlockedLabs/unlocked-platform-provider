package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/rules"
)

// Pago Pago (UTC-11) and Kiritimati (UTC+14) are 25 hours apart, so it's
// always a different day at each: the checks below hold at any hour.
const (
	behindZone = "Pacific/Pago_Pago"
	aheadZone  = "Pacific/Kiritimati"
)

func todayIn(zone string) models.Date {
	return models.TodayIn(models.Location(zone), time.Now())
}

// TestAgreementEndsOnTheFacilitysOwnDay checks an agreement's end date is
// read in each facility's timezone: on the day it ends at one facility,
// another facility still a day behind keeps enrolling and launching.
func TestAgreementEndsOnTheFacilitysOwnDay(t *testing.T) {
	f := newFixture(t)
	coreExec(t, f.owner, "UPDATE public.facilities SET timezone=$1 WHERE id=1", behindZone)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	ends := todayIn(aheadZone)
	f.db.Exec("UPDATE platform_subscriptions SET ends_at=?", ends)
	if code, msg, _ := f.enroll(101, "5"); code != http.StatusOK {
		t.Fatalf("enrollment refused while the agreement runs at the facility: %d %s", code, msg)
	}
	f.approve("6")
	// My Learning lists course 5 and offers course 6 while the term runs.
	learning := func() (courses, available int) {
		var out struct {
			Courses   []map[string]any `json:"courses"`
			Available []map[string]any `json:"available_courses"`
		}
		_ = json.Unmarshal(f.ok(residentOne, "GET", "/api/platform-provider/my-learning", nil), &out)
		return len(out.Courses), len(out.Available)
	}
	if c, a := learning(); c != 1 || a != 1 {
		t.Fatalf("My Learning while the agreement runs: %d courses, %d available", c, a)
	}
	store := database.NewDB(f.db, nil)
	hasCourse := func() (bool, error) {
		today, err := rules.FacilityToday(context.Background(), store, 1)
		if err != nil {
			return false, err
		}
		return rules.ResidentHasCourse(context.Background(), store, 1, 1, 101, "5", today)
	}
	has, err := hasCourse()
	if err != nil || !has {
		t.Fatalf("launch refused while the agreement runs at the facility: %v %v", has, err)
	}

	// The same agreement, read where it's already the end date.
	coreExec(t, f.owner, "UPDATE public.facilities SET timezone=$1 WHERE id=1", aheadZone)
	f.refused(warden, "POST", "/api/platform-provider/providers/1/enroll", map[string]any{"user_id": 102, "course_id": "5"},
		"The configured agreement term is not active")
	if has, err := hasCourse(); err != nil || has {
		t.Fatalf("launch allowed on the agreement's end date: %v %v", has, err)
	}
	if c, a := learning(); c != 0 || a != 0 {
		t.Fatalf("My Learning on the agreement's end date: %d courses, %d available", c, a)
	}
}

// TestVerificationDateIsTodayWhereTheAgreementApplies checks a verification
// date of today is accepted when it's today at a covered facility, even if
// it's still yesterday in UTC, and refused when it's tomorrow everywhere the
// agreement applies.
func TestVerificationDateIsTodayWhereTheAgreementApplies(t *testing.T) {
	f := newFixture(t)
	coreExec(t, f.owner, "UPDATE public.facilities SET timezone=$1 WHERE id=1", aheadZone)
	coreExec(t, f.owner, "UPDATE public.facilities SET timezone=$1 WHERE id=2", behindZone)
	agreement := func(covered uint) map[string]any {
		return map[string]any{
			"provider_id": 1, "product": "Courses", "quantity": 3, "policy": "non_reusable",
			"customer_reference": "CUST-1", "contract_reference": "PO-1", "counting_rules": "one per resident",
			"reassignment_rules": "per term", "evidence_reference": "signed order", "vendor_confirmed": true,
			"verified_on": todayIn(aheadZone).String(), "starts_at": "2020-01-01", "ends_at": "2099-01-01",
			"covered_facility_ids": []uint{covered},
		}
	}
	f.ok(central, "PUT", "/api/platform-provider/subscriptions", agreement(1))
	f.fieldRefused(central, "PUT", "/api/platform-provider/subscriptions", agreement(2), "Verification date cannot be in the future.", "verified_on")
}

// TestDatesAreCalendarDays checks agreement dates are saved and returned as
// plain days, and that a page sending midnight UTC keeps the day it meant.
func TestDatesAreCalendarDays(t *testing.T) {
	for in, want := range map[string]string{
		"2027-03-01":               "2027-03-01",
		"2027-03-01T00:00:00.000Z": "2027-03-01",
		"2027-03-01T00:00:00Z":     "2027-03-01",
	} {
		d, err := models.ParseDate(in)
		if err != nil || d.String() != want {
			t.Errorf("%s: got %v %v, want %s", in, d, err, want)
		}
	}
	end, _ := models.ParseDate("2027-03-01")
	day := func(s string) models.Date { d, _ := models.ParseDate(s); return d }
	if !models.InTerm(nil, &end, day("2027-02-28")) || models.InTerm(nil, &end, day("2027-03-01")) {
		t.Error("access should stop on the end date itself")
	}
}
