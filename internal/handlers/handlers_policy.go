package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

func (s *server) policyAllocation(r *http.Request) (models.Allocation, error) {
	var a models.Allocation
	id, ok := pathID(r, "allocation")
	if !ok {
		return a, fail("Choose a saved facility allocation")
	}
	if s.DB.WithContext(r.Context()).First(&a, id).Error != nil {
		return a, fail("Facility allocation not found")
	}
	return a, nil
}

func (s *server) handleResidentPolicyGet(w http.ResponseWriter, r *http.Request) error {
	a, e := s.policyAllocation(r)
	if e != nil {
		return e
	}
	var p models.ResidentPolicy
	e = s.DB.WithContext(r.Context()).First(&p, "allocation_id=?", a.ID).Error
	if errors.Is(e, gorm.ErrRecordNotFound) {
		p = models.ResidentPolicy{AllocationID: a.ID, Discussions: "read_only", Status: "pending"}
	} else if e != nil {
		return e
	}
	writeData(w, http.StatusOK, p)
	return nil
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// restrictions is the RestrictionRequest for a policy. The names and levels
// are UnlockEd's; each connector documents which it can enforce.
func restrictions(p models.ResidentPolicy) map[string]string {
	return map[string]string{
		"discussions":    p.Discussions,
		"messaging":      onOff(p.Messaging),
		"roster":         onOff(p.Roster),
		"collaborations": onOff(p.Collaborations),
		"conferences":    onOff(p.Conferences),
	}
}

// handleResidentPolicyApply saves the desired revision before any LMS change,
// so an interrupted apply stays blocked and can be retried. Enrollment and
// launch stay blocked until the connector reports the restrictions verified.
func (s *server) handleResidentPolicyApply(w http.ResponseWriter, r *http.Request) error {
	a, e := s.policyAllocation(r)
	if e != nil {
		return e
	}
	var input models.ResidentPolicy
	if !decode(w, r, 4096, &input) || (input.Discussions != "off" && input.Discussions != "read_only" && input.Discussions != "participate") {
		return fail("Choose a valid discussion restriction")
	}
	ctx := r.Context()
	db := s.DB.WithContext(ctx)
	actor := callerClaims(r).UserID
	p := models.ResidentPolicy{AllocationID: a.ID, Discussions: input.Discussions, Messaging: input.Messaging, Roster: input.Roster, Collaborations: input.Collaborations, Conferences: input.Conferences, ActorID: actor, UpdatedAt: time.Now(), Status: "applying", Message: "Applying resident restrictions. Enrollment and launch are blocked until verification completes."}
	e = db.Transaction(func(tx *gorm.DB) error {
		if e := lockScope(tx, a.ProviderID, a.FacilityID); e != nil {
			return e
		}
		var old models.ResidentPolicy
		e := tx.First(&old, "allocation_id=?", a.ID).Error
		if e != nil && !errors.Is(e, gorm.ErrRecordNotFound) {
			return e
		}
		p.Revision = old.Revision + 1
		p.RoleID = old.RoleID
		if e := tx.Save(&p).Error; e != nil {
			return e
		}
		return recordPolicyEvent(tx, p)
	})
	if e != nil {
		return e
	}
	// Apply under the scope lock, as the original did, so overlapping
	// revisions reach the LMS in order and only the current one is saved.
	e = db.Transaction(func(tx *gorm.DB) error {
		if e := lockScope(tx, a.ProviderID, a.FacilityID); e != nil {
			return e
		}
		var current models.ResidentPolicy
		if e := tx.First(&current, "allocation_id=?", a.ID).Error; e != nil {
			return e
		}
		if current.Revision != p.Revision {
			return fail("A newer policy revision is already being applied")
		}
		issues := []string{}
		reference := p.RoleID
		verified := false
		if pl, err := s.enabledPlatform(ctx, a.ProviderID); err != nil {
			var ue userError
			if !errors.As(err, &ue) {
				return err
			}
			issues = append(issues, "Enable this learning platform before applying restrictions.")
		} else if conn, err := s.connector(pl, providers.OpApplyRestrictions); err != nil {
			issues = append(issues, err.Error())
		} else {
			result, err := conn.ApplyRestrictions(ctx, providers.RestrictionRequest{ScopeID: strconv.FormatUint(uint64(a.ID), 10), Restrictions: restrictions(p)})
			if err != nil {
				issues = append(issues, providerFailed(providers.OpApplyRestrictions, err, "The connector could not verify resident restrictions. Check its connection and permissions, then retry.").Error())
			} else {
				reference = result.Reference
				for _, name := range result.Unsupported {
					issues = append(issues, "This platform cannot enforce the "+name+" restriction.")
				}
				for _, name := range []string{"discussions", "messaging", "roster", "collaborations", "conferences"} {
					if !slices.Contains(result.Enforced, name) && !slices.Contains(result.Unsupported, name) {
						issues = append(issues, "The connector did not report the "+name+" restriction.")
					}
				}
				if !result.Verified {
					issues = append(issues, "The platform's resulting settings were not verified.")
				}
				verified = true
			}
		}
		var existing int64
		if e := tx.Table("lms_course_assignments").Where("provider_id=? AND facility_id=?", a.ProviderID, a.FacilityID).Count(&existing).Error; e != nil {
			return e
		}
		// Restrictions carried by each enrollment (a Canvas role) reach
		// earlier enrollments only when the role is the one they already
		// have, updated in place; a different role doesn't. Platform-wide
		// ones, with no reference (Kolibri's sign-in settings), cover every
		// enrollment at once.
		if existing > 0 && reference != "" && reference != current.RoleID {
			issues = append(issues, "Existing resident enrollments require a verified migration that preserves academic history. No enrollment was replaced; already-open LMS sessions may retain their current access.")
		}
		// The role is recorded once verified: an apply that needed a
		// migration mustn't make the next one look like the same role.
		if verified && len(issues) == 0 {
			p.RoleID = reference
		}
		if verified && len(issues) == 0 {
			p.Status = "verified"
			now := time.Now()
			p.VerifiedAt = &now
			p.Message = "LMS resident restrictions verified. New enrollments use the verified restrictions."
		} else {
			p.Status = "needs_attention"
			p.VerifiedAt = nil
			p.Message = strings.Join(issues, " ") + " New enrollment and launch are blocked."
		}
		p.UpdatedAt = time.Now()
		if e := tx.Save(&p).Error; e != nil {
			return e
		}
		return recordPolicyEvent(tx, p)
	})
	if e != nil {
		return e
	}
	writeData(w, http.StatusOK, p)
	return nil
}

func recordPolicyEvent(tx *gorm.DB, p models.ResidentPolicy) error {
	raw, e := json.Marshal(p)
	if e != nil {
		return e
	}
	return tx.Exec("INSERT INTO lms_resident_policy_events(allocation_id,revision,actor_id,policy,status,message,created_at) VALUES(?,?,?,?,?,?,?)", p.AllocationID, p.Revision, p.ActorID, string(raw), p.Status, p.Message, time.Now()).Error
}
