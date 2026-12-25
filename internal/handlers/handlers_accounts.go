package handlers

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/UnlockedLabs/unlocked-contracts/identity"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/rules"
)

// linkResident is a resident at the facility with no account on the
// platform, whom staff may link to an unmatched account.
type linkResident struct {
	ID       uint   `json:"id"`
	Name     string `json:"name"`
	Username string `json:"username"`
}

// handleReview is the enforcement review, with what staff need to resolve
// its unmatched accounts: their linked residents' names and, where the
// platform's accounts can be linked by hand, the residents to choose from.
// A shared account's residents at other facilities are named only to staff
// who may act for every facility.
func (s *server) handleReview(w http.ResponseWriter, r *http.Request) error {
	p, f, claims, rv, e := s.reviewAccess(r)
	if e != nil {
		return e
	}
	named := func(res accountResident) bool {
		return res.FacilityID == f || claims.CanSwitchFacility()
	}
	var ids []uint
	for _, a := range rv.Accounts {
		for _, res := range a.Residents {
			if named(res) {
				ids = append(ids, res.ID)
			}
		}
	}
	if len(ids) > 0 {
		names, e := s.store.GetResidentNames(r.Context(), ids)
		if e != nil {
			return e
		}
		for _, a := range rv.Accounts {
			for i := range a.Residents {
				if named(a.Residents[i]) {
					a.Residents[i].Name = names[a.Residents[i].ID]
				}
			}
		}
	}
	c, e := s.connector(p, providers.OpListCourses)
	if e != nil {
		return e
	}
	_, canLink := c.(providers.AccountLinker)
	residents := []linkResident{}
	if canLink {
		rows, e := s.store.GetLinkableResidents(r.Context(), p.ID, f)
		if e != nil {
			return e
		}
		for _, res := range rows {
			residents = append(residents, linkResident{ID: res.ID, Name: strings.TrimSpace(res.NameFirst + " " + res.NameLast), Username: res.Username})
		}
	}
	writeData(w, http.StatusOK, struct {
		review
		CanLink       bool           `json:"can_link"`
		LinkResidents []linkResident `json:"link_residents"`
	}{rv, canLink, residents})
	return nil
}

// platformAccount is the account a request names: a platform's user ID.
func platformAccount(r *http.Request) (string, error) {
	a := r.PathValue("account")
	if a == "" || len(a) > 128 || strings.ContainsAny(a, "/\\") {
		return "", fail("Invalid platform account")
	}
	return a, nil
}

// reviewedAccount is the account a request names, refused unless it's one
// of the facility's unmatched accounts in its review: staff may link or
// mark only those, not any account on the platform.
func (s *server) reviewedAccount(r *http.Request) (models.Platform, uint, *identity.Claims, string, error) {
	account, e := platformAccount(r)
	if e != nil {
		return models.Platform{}, 0, callerClaims(r), "", e
	}
	p, f, claims, rv, e := s.reviewAccess(r)
	if e != nil {
		return p, f, claims, "", e
	}
	if !slices.ContainsFunc(rv.Accounts, func(a unmatchedAccount) bool { return a.ID == account }) {
		return p, f, claims, "", fail(msgAccountNotReviewed)
	}
	return p, f, claims, account, nil
}

// handleLinkAccount links an unmatched platform account to a resident at
// the facility, once the platform confirms it's a student's with one login.
// Its enrollments are read first, for the link to record while enforcement
// is on.
//
// A link repeated after a timeout, of an account already linked to the
// resident, answers linked: the account has left the review by then.
func (s *server) handleLinkAccount(w http.ResponseWriter, r *http.Request) error {
	account, e := platformAccount(r)
	if e != nil {
		return e
	}
	p, f, claims, rv, e := s.reviewAccess(r)
	if e != nil {
		return e
	}
	var in struct {
		UserID uint `json:"user_id"`
	}
	if !decode(w, r, 1024, &in) || in.UserID == 0 {
		return fail("Choose a resident")
	}
	if !slices.ContainsFunc(rv.Accounts, func(a unmatchedAccount) bool { return a.ID == account }) {
		linked, e := rules.LinkedTo(r.Context(), s.store, p.ID, f, account, in.UserID)
		if e != nil {
			return e
		}
		if !linked {
			return fail(msgAccountNotReviewed)
		}
		writeData(w, http.StatusOK, map[string]string{"status": "linked"})
		return nil
	}
	c, e := s.connector(p, providers.OpListCourses)
	if e != nil {
		return e
	}
	linker, ok := c.(providers.AccountLinker)
	if !ok {
		return fail("This platform's accounts can't be linked by hand. A resident's account is linked when they first sign in to the platform.")
	}
	ctx := r.Context()
	options, e := s.facilityOptions(ctx, p, c, f)
	if e != nil {
		return e
	}
	e = s.store.WithResidentLock(ctx, p.ID, in.UserID, func() error {
		acct, e := linker.CheckLinkableAccount(ctx, account)
		if errors.Is(e, providers.ErrStaffEnrollment) {
			return fail("This platform account is an admin or has a teacher, TA, designer or observer enrollment, so it can't be linked to a resident.")
		}
		if e != nil {
			return providerFailed(providers.OpListEnrollments, e, "The platform account could not be checked")
		}
		rows, e := residentEnrollments(ctx, c, options, account, "The platform account's enrollments could not be read, so it wasn't linked")
		if e != nil {
			return e
		}
		enrollments := map[string][]rules.ReviewedEnrollment{}
		for _, row := range rows {
			enrollments[row.CourseID] = append(enrollments[row.CourseID], rules.ReviewedEnrollment{ID: row.ID, StudentID: row.StudentID, State: row.State})
		}
		actor := claims.UserID
		login := acct.LoginID
		m := models.UserMapping{ProviderPlatformID: p.ID, UserID: in.UserID, ExternalUserID: account, ExternalUsername: acct.LoginName, ExternalLoginID: &login, CreateUserID: &actor}
		return rules.LinkUnmatchedAccount(ctx, s.store, f, &m, enrollments)
	})
	if e != nil {
		return e
	}
	writeData(w, http.StatusOK, map[string]string{"status": "linked"})
	return nil
}

// handleMarkNotResident marks an unmatched account as not a resident's, so it
// stops holding back withdrawals and restrictions.
func (s *server) handleMarkNotResident(w http.ResponseWriter, r *http.Request) error {
	p, f, claims, account, e := s.reviewedAccount(r)
	if e != nil {
		return e
	}
	if e = rules.MarkNotResident(r.Context(), s.store, p.ID, f, claims.UserID, account); e != nil {
		return e
	}
	writeData(w, http.StatusOK, map[string]string{"status": "marked"})
	return nil
}

func (s *server) handleUnmarkNotResident(w http.ResponseWriter, r *http.Request) error {
	p, f, claims, e := s.accessScope(r)
	if e != nil {
		return e
	}
	account, e := platformAccount(r)
	if e != nil {
		return e
	}
	if e = rules.UnmarkNotResident(r.Context(), s.store, p.ID, f, account, claims.CanSwitchFacility()); e != nil {
		return e
	}
	writeData(w, http.StatusOK, map[string]string{"status": "unmarked"})
	return nil
}
