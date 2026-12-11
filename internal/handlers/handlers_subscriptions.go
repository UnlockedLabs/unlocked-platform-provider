package handlers

import (
	"errors"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

const signInCheckLabel = "Resident sign-in registration"

func providerFilter(q *gorm.DB, r *http.Request) (*gorm.DB, error) {
	raw := r.URL.Query().Get("provider_id")
	if raw == "" {
		return q, nil
	}
	id, e := strconv.ParseUint(raw, 10, 32)
	if e != nil || id == 0 {
		return nil, fail("Select a valid learning platform")
	}
	return q.Where("provider_id=?", id), nil
}

// historyLocked reports whether editing an agreement from saved to in
// changes what its seat history depends on: a recorded customer or contract
// reference, the product, or a verified policy and its term. Save and Test
// setup both use it, on input trimmed and defaulted as save does.
func historyLocked(saved, in models.Subscription) bool {
	policy := in.Policy
	if policy == "" {
		policy = "unverified"
	}
	changed := func(old, next string) bool { return old != strings.TrimSpace(next) }
	return (saved.CustomerReference != "" && changed(saved.CustomerReference, in.CustomerReference)) ||
		(saved.ContractReference != "" && changed(saved.ContractReference, in.ContractReference)) ||
		changed(saved.Product, in.Product) ||
		(saved.Policy != "unverified" && (saved.Policy != policy || !sameTime(saved.StartsAt, in.StartsAt) || !sameTime(saved.EndsAt, in.EndsAt)))
}

func sameTime(a, b *time.Time) bool {
	return a == nil && b == nil || a != nil && b != nil && a.Equal(*b)
}

// normalizeSubscription trims an agreement's text and defaults its policy
// to "unverified", as save stores it. Save and Test setup both check the
// normalized form, so they agree.
// maxSeats bounds seat quantities, well inside the integer columns, so a
// mistyped number is refused rather than failing the save.
const maxSeats = 1_000_000

func normalizeSubscription(s *models.Subscription) {
	for _, v := range []*string{&s.CustomerReference, &s.ContractReference, &s.Product, &s.RenewalNotes, &s.CountingRules, &s.ReassignmentRules, &s.EvidenceReference} {
		*v = strings.TrimSpace(*v)
	}
	if s.Policy == "" {
		s.Policy = "unverified"
	}
}

func validateSubscription(s *models.Subscription) error {
	normalizeSubscription(s)
	for _, v := range []string{s.CustomerReference, s.ContractReference, s.Product, s.RenewalNotes, s.CountingRules, s.ReassignmentRules, s.EvidenceReference} {
		if len(v) > 4000 {
			return fail("Agreement text fields must be 4000 characters or fewer")
		}
	}
	// Product is the agreement's name as the contract gives it, and optional.
	if s.ProviderID == 0 || s.Quantity < 0 || s.Quantity > maxSeats {
		return fail("Choose a platform and a seat quantity from 0 to 1,000,000")
	}
	if s.Policy != "unverified" && s.Policy != "non_reusable" && s.Policy != "term_reusable" {
		return fail("Choose a valid license policy")
	}
	if s.EndsAt != nil && (s.StartsAt == nil || !s.EndsAt.After(*s.StartsAt)) {
		return fail("Agreement expiration must follow its start date")
	}
	if s.VerifiedOn != nil && s.VerifiedOn.UTC().Format("2006-01-02") > time.Now().UTC().Format("2006-01-02") {
		return fail("Verification date cannot be in the future")
	}
	if len(s.CoveredFacilityIDs) > 1000 {
		return fail("Too many covered facilities")
	}
	seen := map[uint]bool{}
	ids := []uint{}
	for _, f := range s.CoveredFacilityIDs {
		if f == 0 {
			return fail("Choose valid covered facilities")
		}
		if !seen[f] {
			ids = append(ids, f)
			seen[f] = true
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	s.CoveredFacilityIDs = ids
	if s.Policy != "unverified" {
		if !s.VendorConfirmed || s.StartsAt == nil || s.EndsAt == nil || len(ids) == 0 {
			return fail("Confirm the vendor terms and provide agreement dates and covered facilities before selecting a verified policy")
		}
		if missing := missingVerifiedDetails(*s); len(missing) > 0 {
			labels := make([]string, len(missing))
			for i, m := range missing {
				labels[i] = m.label
			}
			return fail("A confirmed seat policy needs its agreement details. Fill in: " + strings.Join(labels, ", "))
		}
	} else {
		s.VendorConfirmed = false
		s.VerifiedBy = nil
	}
	return nil
}

func (s *server) handleSubscriptions(w http.ResponseWriter, r *http.Request) error {
	db := s.DB.WithContext(r.Context())
	rows := []models.Subscription{}
	q, err := providerFilter(db.Order("provider_id,id"), r)
	if err != nil {
		return err
	}
	if e := q.Find(&rows).Error; e != nil {
		return e
	}
	for i := range rows {
		rows[i].CoveredFacilityIDs = []uint{}
		if e := db.Model(&models.SubscriptionFacility{}).Where("subscription_id=?", rows[i].ID).Order("facility_id").Pluck("facility_id", &rows[i].CoveredFacilityIDs).Error; e != nil {
			return e
		}
		if e := db.Model(&models.Allocation{}).Where("subscription_id=?", rows[i].ID).Select("COALESCE(sum(quantity),0)").Scan(&rows[i].Allocated).Error; e != nil {
			return e
		}
	}
	writeData(w, http.StatusOK, rows)
	return nil
}

func countFacilities(db *gorm.DB, ids []uint) (int64, error) {
	var count int64
	err := db.Model(&models.Facility{}).Where("id IN ?", ids).Count(&count).Error
	return count, err
}

func (s *server) handleSubscriptionSave(w http.ResponseWriter, r *http.Request) error {
	var in models.Subscription
	if !decode(w, r, 32768, &in) {
		return fail("Invalid agreement record")
	}
	if e := validateSubscription(&in); e != nil {
		return e
	}
	c := callerClaims(r)
	if _, found, err := s.anyPlatform(r.Context(), in.ProviderID); err != nil {
		return err
	} else if !found {
		return fail("Platform not found")
	}
	e := s.DB.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		if e := lockSubscriptions(tx); e != nil {
			return e
		}
		if len(in.CoveredFacilityIDs) > 0 {
			count, e := countFacilities(tx, in.CoveredFacilityIDs)
			if e != nil {
				return e
			}
			if count != int64(len(in.CoveredFacilityIDs)) {
				return fail("A covered facility no longer exists")
			}
		}
		var old models.Subscription
		allocations := []models.Allocation{}
		if in.ID != 0 {
			if tx.First(&old, in.ID).Error != nil {
				return fail("Agreement not found")
			}
			if old.ProviderID != in.ProviderID {
				return fail("An existing agreement cannot be moved to another platform")
			}
			if e := tx.Where("subscription_id=?", in.ID).Order("facility_id,id").Find(&allocations).Error; e != nil {
				return e
			}
		}
		var total int64
		for _, a := range allocations {
			if e := database.LockScope(tx, a.ProviderID, a.FacilityID); e != nil {
				return e
			}
			total += int64(a.Quantity)
			if !slices.Contains(in.CoveredFacilityIDs, a.FacilityID) {
				return fail("Retain facilities that already have allocations under this agreement")
			}
			var used int64
			if e := tx.Model(&models.Seat{}).Where("allocation_id=?", a.ID).Count(&used).Error; e != nil {
				return e
			}
			if used > 0 && historyLocked(old, in) {
				return fail("This agreement has seat history; preserve its customer/contract references, product, verified policy and term")
			}
		}
		if total > int64(in.Quantity) {
			return fail("Purchased quantity cannot be smaller than the total facility allocations, including disabled allocations")
		}
		in.ActorID = c.UserID
		in.UpdatedAt = time.Now()
		if in.Policy != "unverified" {
			in.VerifiedBy = &c.UserID
		} else {
			in.VerifiedBy = nil
		}
		if e := tx.Save(&in).Error; e != nil {
			return e
		}
		if e := tx.Where("subscription_id=?", in.ID).Delete(&models.SubscriptionFacility{}).Error; e != nil {
			return e
		}
		for _, id := range in.CoveredFacilityIDs {
			if e := tx.Create(&models.SubscriptionFacility{SubscriptionID: in.ID, FacilityID: id}).Error; e != nil {
				return e
			}
		}
		for _, a := range allocations {
			a.Policy = in.Policy
			a.StartsAt = nil
			a.EndsAt = nil
			if in.Policy == "term_reusable" {
				a.StartsAt = in.StartsAt
				a.EndsAt = in.EndsAt
			}
			a.ActorID = c.UserID
			a.UpdatedAt = time.Now()
			if e := tx.Save(&a).Error; e != nil {
				return e
			}
		}
		in.Allocated = total
		return nil
	})
	if e != nil {
		// The checks above mirror the table's; a gap between them is the
		// admin's input to fix, not a server error.
		if strings.Contains(e.Error(), "lms_subscriptions_check") {
			return fail("The agreement is missing details its seat policy needs. Run Test setup to see which.")
		}
		return e
	}
	writeData(w, http.StatusOK, in)
	return nil
}

// checkSubscription checks an allocation's subscription record as central
// office entered and attested it: scope, policy and dates. Nothing here
// validates the vendor entitlement itself.
func checkSubscription(tx *gorm.DB, a models.Allocation) error {
	if a.SubscriptionID == nil {
		return nil
	}
	var sub models.Subscription
	if tx.First(&sub, *a.SubscriptionID).Error != nil {
		return fail("Agreement record is unavailable")
	}
	var covered int64
	if e := tx.Model(&models.SubscriptionFacility{}).Where("subscription_id=? AND facility_id=?", sub.ID, a.FacilityID).Count(&covered).Error; e != nil {
		return e
	}
	if sub.ProviderID != a.ProviderID || covered != 1 || sub.Policy != a.Policy {
		return fail("Agreement scope or policy does not match the facility allocation")
	}
	now := time.Now()
	if sub.StartsAt != nil && now.Before(*sub.StartsAt) || sub.EndsAt != nil && !now.Before(*sub.EndsAt) {
		return fail("The configured agreement term is not active")
	}
	return nil
}

func validateAllocation(a models.Allocation) error {
	if a.ProviderID == 0 || a.FacilityID == 0 {
		return fail("Choose a platform and facility")
	}
	// A covered institution's allocation must give it seats; uncheck
	// "available" to pause an institution instead of zeroing its seats.
	if a.Quantity < 1 {
		return fail("Assign at least 1 seat to this facility")
	}
	if a.Quantity > maxSeats {
		return fail("Seat quantities must be 1,000,000 or fewer")
	}
	if a.Policy == "non_reusable" || a.Policy == "unverified" {
		if a.StartsAt != nil || a.EndsAt != nil {
			return fail("Non-reusable seats do not use a license term")
		}
		return nil
	}
	if a.Policy != "term_reusable" || a.StartsAt == nil || a.EndsAt == nil || !a.EndsAt.After(*a.StartsAt) {
		return fail("Reusable seats require a valid license start and end")
	}
	return nil
}

func (s *server) handleAllocations(w http.ResponseWriter, r *http.Request) error {
	rows := []models.Allocation{}
	q, err := providerFilter(s.DB.WithContext(r.Context()).Order("facility_id,provider_id"), r)
	if err != nil {
		return err
	}
	if e := q.Find(&rows).Error; e != nil {
		return e
	}
	writeData(w, http.StatusOK, rows)
	return nil
}

func (s *server) handleAllocationSave(w http.ResponseWriter, r *http.Request) error {
	var in models.Allocation
	if !decode(w, r, 4096, &in) {
		return fail("Invalid allocation")
	}
	c := callerClaims(r)
	if in.ProviderID != 0 {
		if _, found, err := s.anyPlatform(r.Context(), in.ProviderID); err != nil {
			return err
		} else if !found {
			return fail("Platform or facility not found")
		}
	}
	e := s.DB.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		if e := lockSubscriptions(tx); e != nil {
			return e
		}
		if e := database.LockScope(tx, in.ProviderID, in.FacilityID); e != nil {
			return e
		}
		var f models.Facility
		if in.ProviderID == 0 || tx.First(&f, in.FacilityID).Error != nil {
			return fail("Platform or facility not found")
		}
		var old models.Allocation
		err := tx.Where("provider_id=? AND facility_id=?", in.ProviderID, in.FacilityID).First(&old).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if in.SubscriptionID == nil {
			return fail("Select the agreement that funds this allocation")
		}
		var sub models.Subscription
		if tx.First(&sub, *in.SubscriptionID).Error != nil || sub.ProviderID != in.ProviderID {
			return fail("Choose an agreement for this platform")
		}
		var covered int64
		if e := tx.Model(&models.SubscriptionFacility{}).Where("subscription_id=? AND facility_id=?", sub.ID, in.FacilityID).Count(&covered).Error; e != nil {
			return e
		}
		if covered != 1 {
			return fail("This facility is not covered by the selected agreement")
		}
		var allocated int64
		if e := tx.Model(&models.Allocation{}).Where("subscription_id=? AND id<>?", sub.ID, old.ID).Select("COALESCE(sum(quantity),0)").Scan(&allocated).Error; e != nil {
			return e
		}
		if int64(in.Quantity) > int64(sub.Quantity)-allocated {
			return fail("Facility allocations would exceed the agreement's purchased quantity")
		}
		in.Policy = sub.Policy
		in.StartsAt = nil
		in.EndsAt = nil
		if in.Policy == "term_reusable" {
			in.StartsAt = sub.StartsAt
			in.EndsAt = sub.EndsAt
		}
		if e := validateAllocation(in); e != nil {
			return e
		}
		if old.ID != 0 {
			var used int64
			if e := tx.Model(&models.Seat{}).Where("allocation_id=? AND status <> 'released'", old.ID).Count(&used).Error; e != nil {
				return e
			}
			if int64(in.Quantity) < used {
				return fail("Seat quantity cannot be smaller than reserved, active and consumed seats")
			}
			if used > 0 && ((old.SubscriptionID != nil && *old.SubscriptionID != *in.SubscriptionID) || old.Policy != "unverified" && (old.Policy != in.Policy || !sameTime(old.StartsAt, in.StartsAt) || !sameTime(old.EndsAt, in.EndsAt))) {
				return fail("This allocation already has seat history; retain its license policy and term")
			}
			in.ID = old.ID
		} else {
			in.ID = 0
		}
		in.ActorID = c.UserID
		in.UpdatedAt = time.Now()
		return tx.Save(&in).Error
	})
	if e != nil {
		return e
	}
	writeData(w, http.StatusOK, in)
	return nil
}

// verifiedDetail is an agreement detail a confirmed (verified) seat policy
// must record, as the lms_subscriptions check requires; label is the field's
// name on the agreement form.
type verifiedDetail struct{ key, label string }

// missingVerifiedDetails lists the details s, with a confirmed seat policy,
// hasn't filled in.
func missingVerifiedDetails(s models.Subscription) []verifiedDetail {
	var out []verifiedDetail
	for _, d := range []struct {
		verifiedDetail
		value string
	}{
		{verifiedDetail{"customer_reference", "Vendor customer / account reference"}, s.CustomerReference},
		{verifiedDetail{"contract_reference", "Contract or order number"}, s.ContractReference},
		{verifiedDetail{"counting_rules", "Vendor counting rules"}, s.CountingRules},
		{verifiedDetail{"reassignment_rules", "Vendor reassignment rules"}, s.ReassignmentRules},
		{verifiedDetail{"evidence_reference", "Contract evidence"}, s.EvidenceReference},
	} {
		if strings.TrimSpace(d.value) == "" {
			out = append(out, d.verifiedDetail)
		}
	}
	if s.VerifiedOn == nil {
		out = append(out, verifiedDetail{"verified_on", "Vendor rules verified on"})
	}
	return out
}

func subscriptionInputErrors(s models.Subscription) map[string]string {
	out := map[string]string{}
	if s.ProviderID == 0 {
		out["provider_id"] = "Select a learning platform."
	}
	if s.Quantity < 0 {
		out["quantity"] = "Purchased seats must be zero or a positive whole number."
	} else if s.Quantity > maxSeats {
		out["quantity"] = "Purchased seats must be 1,000,000 or fewer."
	}
	if s.Policy != "unverified" && s.Policy != "non_reusable" && s.Policy != "term_reusable" {
		out["policy"] = "Select a license policy."
	}
	if s.EndsAt != nil && (s.StartsAt == nil || !s.EndsAt.After(*s.StartsAt)) {
		out["ends_at"] = "Expiration must be after the agreement start."
	}
	if s.VerifiedOn != nil && s.VerifiedOn.UTC().Format("2006-01-02") > time.Now().UTC().Format("2006-01-02") {
		out["verified_on"] = "Verification date cannot be in the future."
	}
	fields := map[string]string{"customer_reference": s.CustomerReference, "contract_reference": s.ContractReference, "product": s.Product, "renewal_notes": s.RenewalNotes, "counting_rules": s.CountingRules, "reassignment_rules": s.ReassignmentRules, "evidence_reference": s.EvidenceReference}
	for key, value := range fields {
		if len(value) > 4000 {
			out[key] = "Use 4000 characters or fewer."
		}
	}
	if s.Policy == "non_reusable" || s.Policy == "term_reusable" {
		if s.StartsAt == nil {
			out["starts_at"] = "Enter the agreement start."
		}
		if s.EndsAt == nil {
			out["ends_at"] = "Enter the agreement expiration."
		}
		if len(s.CoveredFacilityIDs) == 0 {
			out["covered_facility_ids"] = "Select the facilities covered by this agreement."
		}
		if !s.VendorConfirmed {
			out["vendor_confirmed"] = "Confirm that the rules were checked against vendor evidence."
		}
		for _, d := range missingVerifiedDetails(s) {
			if _, set := out[d.key]; !set {
				out[d.key] = "Required for a confirmed seat policy."
			}
		}
	}
	for _, id := range s.CoveredFacilityIDs {
		if id == 0 {
			out["covered_facility_ids"] = "Select valid covered institutions."
		}
	}
	if len(s.CoveredFacilityIDs) > 1000 {
		out["covered_facility_ids"] = "Too many covered facilities."
	}
	return out
}

// handleSetupCheck tests a subscription form without saving it, including
// the connector's own configuration checks against the LMS.
func (s *server) handleSetupCheck(w http.ResponseWriter, r *http.Request) error {
	var in models.Subscription
	if !decode(w, r, 32768, &in) {
		return fail("The agreement form could not be read. Check its field values.")
	}
	normalizeSubscription(&in)
	ctx := r.Context()
	db := s.DB.WithContext(ctx)
	fields := subscriptionInputErrors(in)
	checks := []providers.SetupCheck{}
	add := func(id, label, status, message string) {
		checks = append(checks, providers.SetupCheck{ID: id, Label: label, Status: status, Message: message})
	}
	if len(fields) > 0 {
		add("form", "Agreement field validation", "fail", "Correct the highlighted fields before saving.")
	} else {
		add("form", "Agreement field validation", "pass", "The entered fields have valid formats and required values for the selected policy.")
	}
	if in.Policy == "unverified" {
		add("contract", "Commercial license terms", "manual", "The license policy has not been confirmed against the vendor agreement. Verify the agreement and confirm the license policy; no automatic reuse is allowed.")
	} else {
		add("contract", "Commercial license terms", "manual", "Vendor terms are administrator-attested. This test cannot validate a contract/order number, purchased entitlement, or legal right to reassign seats with the LMS.")
	}
	if in.StartsAt != nil && time.Now().Before(*in.StartsAt) {
		add("term", "Configured agreement dates", "fail", "This agreement has not started; resident access cannot begin yet.")
	} else if in.EndsAt != nil && !time.Now().Before(*in.EndsAt) {
		add("term", "Configured agreement dates", "fail", "This agreement has expired; update the agreement in platform setup.")
	} else if in.StartsAt == nil || in.EndsAt == nil {
		add("term", "Configured agreement dates", "manual", "The agreement period has not been fully recorded.")
	} else {
		add("term", "Configured agreement dates", "pass", "The entered agreement period includes today.")
	}
	if in.ProviderID != 0 {
		p, found, err := s.anyPlatform(ctx, in.ProviderID)
		if err != nil {
			return err
		}
		if !found {
			add("platform", "Saved platform connection", "fail", "The selected platform could not be found.")
		} else {
			active, err := s.activePlatforms(ctx)
			if err != nil {
				return err
			}
			if _, ok := active[p.ID]; !ok {
				add("enabled", "Platform availability", "fail", "The platform is disabled or archived. Enable it in the platform connection settings when ready.")
			} else {
				add("enabled", "Platform availability", "pass", "The platform is enabled.")
			}
			if len(in.CoveredFacilityIDs) > 0 {
				if count, e := countFacilities(db, in.CoveredFacilityIDs); e != nil || count != int64(len(in.CoveredFacilityIDs)) {
					add("facilities", "Covered facilities", "fail", "A selected facility is invalid or duplicated; review the facility choices.")
				} else {
					add("facilities", "Covered facilities", "pass", "All selected facilities exist in UnlockEd. Contract coverage still requires confirmation against the vendor agreement.")
				}
			} else {
				add("facilities", "Covered facilities", "fail", "Select the facilities covered by this agreement before assigning seats.")
			}
			if in.ID != 0 {
				var saved models.Subscription
				allocations := []models.Allocation{}
				if db.First(&saved, in.ID).Error != nil || saved.ProviderID != in.ProviderID {
					add("saved_record", "Saved agreement identity", "fail", "The saved agreement does not match the selected platform.")
				}
				if db.Where("subscription_id=?", in.ID).Find(&allocations).Error != nil {
					add("allocations", "Facility allocations", "fail", "Existing allocation totals could not be checked.")
				} else {
					total := int64(0)
					coverage := true
					for _, a := range allocations {
						var history int64
						if db.Model(&models.Seat{}).Where("allocation_id=?", a.ID).Count(&history).Error != nil {
							add("history", "Agreement history", "fail", "Existing seat history could not be checked.")
						} else if history > 0 && historyLocked(saved, in) {
							add("history", "Agreement history", "fail", "This agreement has seat history. These edits would change protected customer/contract references, product, verified policy or term and cannot be saved.")
						}
						total += int64(a.Quantity)
						if !slices.Contains(in.CoveredFacilityIDs, a.FacilityID) {
							coverage = false
						}
					}
					if total > int64(in.Quantity) {
						add("allocations", "Facility allocations", "fail", "Existing facility allocations exceed the purchased quantity entered here.")
					} else if !coverage {
						add("allocations", "Facility allocations", "fail", "A facility with an existing allocation is missing from the agreement coverage.")
					} else {
						add("allocations", "Facility allocations", "pass", "Existing allocations fit within the entered purchased quantity and covered facilities.")
					}
				}
			} else {
				add("allocations", "Facility allocations", "not_tested", "This is an unsaved agreement. Save it before adding facility allocations.")
			}
			if isCanvas(p.Type) {
				signOn := []models.Platform{p}
				if err := s.store.AddPlatformOidcIDs(ctx, signOn); err != nil {
					return err
				}
				if signOn[0].OidcID == 0 || p.ExternalAuthProviderID == "" {
					add("sso_registration", signInCheckLabel, "fail", "Register resident sign-in under Resident sign-in on this platform's Platform Setup page.")
				} else {
					add("sso_registration", signInCheckLabel, "pass", "UnlockEd has a registered sign-in client and Canvas authentication-provider reference.")
				}
			}
			var launch models.LaunchConfig
			if db.Where("provider_id=?", p.ID).Limit(1).Find(&launch).Error == nil && launch.ProviderID != 0 {
				if validBrowserOrigin(launch.PublicOrigin) {
					add("browser_origin", "Resident browser address", "pass", "A valid browser address is saved. Browser reachability and resident sign-in still need a live resident test.")
				} else {
					add("browser_origin", "Resident browser address", "fail", "Save a valid resident-facing LMS browser address in the platform details.")
				}
			}
			options := platformOptions(p)
			c, err := s.connector(p, providers.OpCheckConfiguration)
			if _, saml := signInProvisioning(c); err == nil && saml {
				var sp models.SAMLServiceProvider
				if err := db.Where("provider_id=?", p.ID).Limit(1).Find(&sp).Error; err != nil {
					return err
				}
				_, started := c.(providers.SAMLPlatformStarted)
				if sp.ProviderID == 0 {
					add("sso_registration", signInCheckLabel, "fail", "Save "+p.Name+"'s SAML settings under Resident sign-in on this platform's Platform Setup page.")
				} else if started && sp.SigningCertificates == "" {
					add("sso_registration", signInCheckLabel, "fail", "Choose "+p.Name+"'s signing certificate file under Resident sign-in on this platform's Platform Setup page, so UnlockEd can check the sign-in requests it signs.")
				} else {
					add("sso_registration", signInCheckLabel, "pass", "The platform's SAML settings are saved. The platform must also be set up with UnlockEd's metadata; this check doesn't sign anyone in.")
				}
			}
			if err != nil {
				add("connector", "Connector and LMS checks", "fail", err.Error())
			} else if result, err := c.CheckConfiguration(ctx, providers.SetupRequest{Options: options}); err != nil {
				add("connector", "Connector and LMS checks", "fail", providerFailed(providers.OpCheckConfiguration, err, "The connector could not complete the setup test. Check the platform's address, credentials and permissions.").Error())
			} else {
				checks = append(checks, result...)
			}
		}
	}
	status := "checks_passed"
	for _, check := range checks {
		if check.Status == "fail" {
			status = "needs_attention"
			break
		}
	}
	writeData(w, http.StatusOK, map[string]any{"status": status, "checked_at": time.Now().UTC(), "field_errors": fields, "checks": checks, "saved": false})
	return nil
}
