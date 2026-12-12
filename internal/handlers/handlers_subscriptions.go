package handlers

import (
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

const signInCheckLabel = "Resident sign-in registration"

// providerFilter is the provider_id the list was asked for, 0 for all.
func providerFilter(r *http.Request) (uint, error) {
	raw := r.URL.Query().Get("provider_id")
	if raw == "" {
		return 0, nil
	}
	id, e := strconv.ParseUint(raw, 10, 32)
	if e != nil || id == 0 {
		return 0, fail("Select a valid learning platform")
	}
	return uint(id), nil
}

// normalizeSubscription trims an agreement's text and defaults its policy
// to "unverified", as save stores it. Save and Test setup both check the
// normalized form, so they agree.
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
	if s.ProviderID == 0 || s.Quantity < 0 || s.Quantity > database.MaxSeats {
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
	provider, err := providerFilter(r)
	if err != nil {
		return err
	}
	rows, err := s.store.GetSubscriptions(r.Context(), provider)
	if err != nil {
		return err
	}
	writeData(w, http.StatusOK, rows)
	return nil
}

func (s *server) handleSubscriptionSave(w http.ResponseWriter, r *http.Request) error {
	var in models.Subscription
	if !decode(w, r, 32768, &in) {
		return fail("Invalid agreement record")
	}
	if e := validateSubscription(&in); e != nil {
		return e
	}
	if _, found, err := s.anyPlatform(r.Context(), in.ProviderID); err != nil {
		return err
	} else if !found {
		return fail("Platform not found")
	}
	if e := s.store.SaveSubscription(r.Context(), &in, callerClaims(r).UserID); e != nil {
		return e
	}
	writeData(w, http.StatusOK, in)
	return nil
}

func (s *server) handleAllocations(w http.ResponseWriter, r *http.Request) error {
	provider, err := providerFilter(r)
	if err != nil {
		return err
	}
	rows, err := s.store.GetAllocations(r.Context(), provider)
	if err != nil {
		return err
	}
	writeData(w, http.StatusOK, rows)
	return nil
}

func (s *server) handleAllocationSave(w http.ResponseWriter, r *http.Request) error {
	var in models.Allocation
	if !decode(w, r, 4096, &in) {
		return fail("Invalid allocation")
	}
	if in.ProviderID != 0 {
		if _, found, err := s.anyPlatform(r.Context(), in.ProviderID); err != nil {
			return err
		} else if !found {
			return fail("Platform or facility not found")
		}
	}
	if e := s.store.SaveAllocation(r.Context(), &in, callerClaims(r).UserID); e != nil {
		return e
	}
	writeData(w, http.StatusOK, in)
	return nil
}

// verifiedDetail is an agreement detail a confirmed (verified) seat policy
// must record; label is the field's name on the agreement form.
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
	} else if s.Quantity > database.MaxSeats {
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
				count, err := s.store.CountFacilities(ctx, in.CoveredFacilityIDs)
				if err != nil {
					return err
				}
				if count != int64(len(in.CoveredFacilityIDs)) {
					add("facilities", "Covered facilities", "fail", "A selected facility is invalid or duplicated; review the facility choices.")
				} else {
					add("facilities", "Covered facilities", "pass", "All selected facilities exist in UnlockEd. Contract coverage still requires confirmation against the vendor agreement.")
				}
			} else {
				add("facilities", "Covered facilities", "fail", "Select the facilities covered by this agreement before assigning seats.")
			}
			if in.ID != 0 {
				saved, found, err := s.store.GetSubscriptionByID(ctx, in.ID)
				if err != nil {
					return err
				}
				if !found || saved.ProviderID != in.ProviderID {
					add("saved_record", "Saved agreement identity", "fail", "The saved agreement does not match the selected platform.")
				}
				allocations, err := s.store.GetSubscriptionAllocations(ctx, in.ID)
				if err != nil {
					return err
				}
				total := int64(0)
				coverage := true
				for _, a := range allocations {
					history, err := s.store.CountAllocationSeats(ctx, a.ID)
					if err != nil {
						return err
					}
					if history > 0 && database.HistoryLocked(saved, in) {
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
			} else {
				add("allocations", "Facility allocations", "not_tested", "This is an unsaved agreement. Save it before adding facility allocations.")
			}
			launch, found, err := s.store.FindLaunchConfig(ctx, p.ID)
			if err != nil {
				return err
			}
			if found {
				if validBrowserOrigin(launch.PublicOrigin) {
					add("browser_origin", "Resident browser address", "pass", "A valid browser address is saved. Browser reachability and resident sign-in still need a live resident test.")
				} else {
					add("browser_origin", "Resident browser address", "fail", "Save a valid resident-facing LMS browser address in the platform details.")
				}
			}
			options := platformOptions(p)
			c, err := s.connector(p, providers.OpCheckConfiguration)
			if _, saml := signInProvisioning(c); err == nil && saml {
				sp, found, err := s.store.GetSAMLServiceProvider(ctx, p.ID)
				if err != nil {
					return err
				}
				_, started := c.(providers.SAMLPlatformStarted)
				if !found {
					add("sso_registration", signInCheckLabel, "fail", "Save "+p.Name+"'s SAML settings under Resident sign-in on this platform's Platform Setup page.")
				} else if started && sp.SigningCertificates == "" {
					add("sso_registration", signInCheckLabel, "fail", "Choose "+p.Name+"'s signing certificate file under Resident sign-in on this platform's Platform Setup page, so UnlockEd can check the sign-in requests it signs.")
				} else {
					add("sso_registration", signInCheckLabel, "pass", "The platform's SAML settings are saved. The platform must also be set up with UnlockEd's metadata; this check doesn't sign anyone in.")
				}
			}
			if _, registrar := c.(providers.SAMLRegistrar); err == nil && registrar {
				_, found, err := s.store.GetSAMLServiceProvider(ctx, p.ID)
				if err != nil {
					return err
				}
				if !found || p.ExternalAuthProviderID == "" {
					add("sso_registration", signInCheckLabel, "fail", "Set up resident sign-in under Resident sign-in on this platform's Platform Setup page.")
				} else {
					add("sso_registration", signInCheckLabel, "pass", "UnlockEd's sign-in is set up in "+p.Name+" and "+p.Name+"'s SAML settings are saved. This check doesn't sign anyone in.")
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
