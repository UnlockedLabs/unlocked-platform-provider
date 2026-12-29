package handlers

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/rules"
)

func (s *server) policyAllocation(r *http.Request) (models.Allocation, error) {
	id, ok := pathID(r, "allocation")
	if !ok {
		return models.Allocation{}, fail("Choose a saved facility allocation")
	}
	return s.store.GetAllocationByID(r.Context(), id)
}

func (s *server) handleResidentPolicyGet(w http.ResponseWriter, r *http.Request) error {
	a, e := s.policyAllocation(r)
	if e != nil {
		return e
	}
	p, found, e := s.store.GetResidentPolicy(r.Context(), a.ID)
	if e != nil {
		return e
	}
	if !found {
		p = models.ResidentPolicy{AllocationID: a.ID, Discussions: "read_only", Status: "pending"}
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

// handleResidentPolicyApply saves the desired revision before any platform change,
// so an interrupted apply stays blocked and can be retried. Enrollment and
// launch stay blocked until the connector reports the restrictions verified.
// The platform is called with no transaction open; the allocation's policy
// lock keeps overlapping revisions reaching the platform in order, and only the
// current one is saved.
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
	actor := callerClaims(r).UserID
	p := models.ResidentPolicy{AllocationID: a.ID, Discussions: input.Discussions, Messaging: input.Messaging, Roster: input.Roster, Collaborations: input.Collaborations, Conferences: input.Conferences, ActorID: actor, UpdatedAt: time.Now(), Status: "applying", Message: "Applying resident restrictions. Enrollment and launch are blocked until verification completes."}
	e = s.store.WithPolicyLock(ctx, a.ID, func() error {
		if e := rules.StartResidentPolicy(ctx, s.store, a, &p); e != nil {
			return e
		}
		result, e := s.applyRestrictions(ctx, a, p)
		if e != nil {
			return e
		}
		return rules.FinishResidentPolicy(context.WithoutCancel(ctx), s.store, a, &p, result, restrictionsMessage)
	})
	if e != nil {
		return e
	}
	writeData(w, http.StatusOK, p)
	return nil
}

// applyRestrictions asks the platform to apply p and reports what it found.
// A platform that can't be reached is an issue to show, not a failure.
func (s *server) applyRestrictions(ctx context.Context, a models.Allocation, p models.ResidentPolicy) (rules.AppliedRestrictions, error) {
	out := rules.AppliedRestrictions{Issues: []string{}, Reference: p.RoleID}
	pl, err := s.enabledPlatform(ctx, a.ProviderID)
	if err != nil {
		if _, _, ok := pageMessage(err); !ok {
			return out, err
		}
		out.Issues = append(out.Issues, "Enable this learning platform before applying restrictions.")
		return out, nil
	}
	conn, err := s.connector(pl, providers.OpApplyRestrictions)
	if err != nil {
		out.Issues = append(out.Issues, err.Error())
		return out, nil
	}
	result, err := conn.ApplyRestrictions(ctx, providers.RestrictionRequest{ScopeID: strconv.FormatUint(uint64(a.ID), 10), Restrictions: restrictions(p)})
	if err != nil {
		out.Issues = append(out.Issues, providerFailed(providers.OpApplyRestrictions, err, "The connector could not verify resident restrictions. Check its connection and permissions, then retry.").Error())
		return out, nil
	}
	out.Reference = result.Reference
	for _, name := range result.Unsupported {
		out.Issues = append(out.Issues, "This platform cannot enforce the "+name+" restriction.")
	}
	for _, name := range []string{"discussions", "messaging", "roster", "collaborations", "conferences"} {
		if !slices.Contains(result.Enforced, name) && !slices.Contains(result.Unsupported, name) {
			out.Issues = append(out.Issues, "The connector did not report the "+name+" restriction.")
		}
	}
	if !result.Verified {
		out.Issues = append(out.Issues, "The platform's resulting settings were not verified.")
	}
	out.Verified = true
	return out, nil
}
