package licenses

import (
	"testing"
	"time"
)

func TestConsumedEntitlementNeverReplenishes(t *testing.T) {
	a := Allocation{Policy: NonReusable, Quantity: 2, Active: 1}
	before, _ := a.Available(time.Now())
	a.Active--
	a.Consumed++
	after, err := a.Available(time.Now())
	if err != nil || before != 1 || after != before {
		t.Fatalf("completion replenished seat: %d %d %v", before, after, err)
	}
}
func TestRotatingSeatExpiresAtTermEnd(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(1, 0, 0)
	a := Allocation{Policy: TermReusable, Quantity: 1, Active: 1, StartsAt: start, EndsAt: end}
	a.Active--
	if n, e := a.Available(start); n != 1 || e != nil {
		t.Fatal(n, e)
	}
	if n, e := a.Available(end); n != 0 || e != nil {
		t.Fatal(n, e)
	}
	if n, e := a.Available(start.Add(-time.Second)); n != 0 || e != nil {
		t.Fatal(n, e)
	}
}
func TestInvalidAndOverallocatedBalances(t *testing.T) {
	for _, a := range []Allocation{
		{Policy: NonReusable, Quantity: 1, Active: 1, Reserved: 1},
		{Policy: NonReusable, Quantity: -1},
		{Policy: ""},
		{Policy: TermReusable, Quantity: 1},
	} {
		if _, err := a.Available(time.Now()); err == nil {
			t.Fatalf("accepted %+v", a)
		}
	}
}
