package handlers

import (
	"strings"
	"testing"
	"time"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// verifiedAgreement is a confirmed agreement with every detail filled in.
func verifiedAgreement() models.Subscription {
	start := models.DateOf(time.Now().AddDate(0, -1, 0))
	end := models.DateOf(time.Now().AddDate(1, 0, 0))
	verified := models.DateOf(time.Now().AddDate(0, 0, -1))
	return models.Subscription{
		ProviderID: 1, Product: "Courses", Quantity: 3, Policy: "term_reusable",
		CustomerReference: "CUST-1", ContractReference: "PO-1", CountingRules: "one per resident",
		ReassignmentRules: "per term", EvidenceReference: "signed order", VendorConfirmed: true,
		VerifiedOn: &verified, StartsAt: &start, EndsAt: &end, CoveredFacilityIDs: []uint{1},
	}
}

// TestConfirmedAgreementNeedsEveryDetail checks validateSubscription refuses
// a confirmed seat policy missing any one detail, blank text included, so the
// rule needs no database check.
func TestConfirmedAgreementNeedsEveryDetail(t *testing.T) {
	for _, policy := range []string{"non_reusable", "term_reusable"} {
		s := verifiedAgreement()
		s.Policy = policy
		if err := validateSubscription(&s, models.DateOf(time.Now())); err != nil {
			t.Fatalf("%s: complete agreement refused: %v", policy, err)
		}
		for name, strip := range map[string]func(*models.Subscription){
			"vendor_confirmed":   func(s *models.Subscription) { s.VendorConfirmed = false },
			"starts_at":          func(s *models.Subscription) { s.StartsAt = nil },
			"ends_at":            func(s *models.Subscription) { s.EndsAt = nil },
			"covered":            func(s *models.Subscription) { s.CoveredFacilityIDs = nil },
			"verified_on":        func(s *models.Subscription) { s.VerifiedOn = nil },
			"customer_reference": func(s *models.Subscription) { s.CustomerReference = "  " },
			"contract_reference": func(s *models.Subscription) { s.ContractReference = "" },
			"counting_rules":     func(s *models.Subscription) { s.CountingRules = "\t" },
			"reassignment_rules": func(s *models.Subscription) { s.ReassignmentRules = "" },
			"evidence_reference": func(s *models.Subscription) { s.EvidenceReference = " " },
		} {
			s := verifiedAgreement()
			s.Policy = policy
			strip(&s)
			if err := validateSubscription(&s, models.DateOf(time.Now())); err == nil {
				t.Errorf("%s without %s accepted", policy, name)
			}
		}
	}
	// The term's dates have no database check either.
	for name, dates := range map[string]func(*models.Subscription){
		"ending before it starts":  func(s *models.Subscription) { s.EndsAt, s.StartsAt = s.StartsAt, s.EndsAt },
		"ending the day it starts": func(s *models.Subscription) { s.EndsAt = s.StartsAt },
		"ending with no start":     func(s *models.Subscription) { s.Policy, s.StartsAt = "unverified", nil },
	} {
		s := verifiedAgreement()
		dates(&s)
		if err := validateSubscription(&s, models.DateOf(time.Now())); err == nil || !strings.Contains(err.Error(), "expiration must follow") {
			t.Errorf("term %s: %v", name, err)
		}
	}
	// An unverified agreement keeps no confirmation.
	s := verifiedAgreement()
	s.Policy = "unverified"
	verifier := uint(9)
	s.VerifiedBy = &verifier
	if err := validateSubscription(&s, models.DateOf(time.Now())); err != nil || s.VendorConfirmed || s.VerifiedBy != nil {
		t.Errorf("unverified agreement: %v, confirmed %v, verified by %v", err, s.VendorConfirmed, s.VerifiedBy)
	}
}

// TestOrgUnitPattern checks the school ID rule the save applies, which has no
// database check behind it.
func TestOrgUnitPattern(t *testing.T) {
	for _, ok := range []string{"6592", "a", "School_1.2:3-4", strings.Repeat("9", 64)} {
		if !orgUnitPattern.MatchString(ok) {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range []string{"", "65 92", "6592\n", "\n6592", "école", "65/92", strings.Repeat("9", 65)} {
		if orgUnitPattern.MatchString(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}
