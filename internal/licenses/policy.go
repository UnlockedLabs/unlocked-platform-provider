// Package licenses defines accounting rules independently of provider activation.
// It does not grant access, persist records, or infer when a provider consumes a seat.
package licenses

import (
	"errors"
	"time"
)

type Policy string

const (
	NonReusable  Policy = "non_reusable"
	TermReusable Policy = "term_reusable"
)

type Allocation struct {
	Policy   Policy
	Quantity int
	StartsAt time.Time
	EndsAt   time.Time
	Reserved int
	Active   int
	// Consumed includes completed entitlements and excludes Active.
	Consumed int
}

// Available is a pure accounting check. Active non-reusable seats remain used
// when transferred to Consumed; releasing a reusable seat reduces Active.
func (a Allocation) Available(now time.Time) (int, error) {
	if a.Quantity < 0 || a.Reserved < 0 || a.Active < 0 || a.Consumed < 0 {
		return 0, errors.New("negative license accounting")
	}
	switch a.Policy {
	case NonReusable:
		if !a.StartsAt.IsZero() || !a.EndsAt.IsZero() {
			return 0, errors.New("non-reusable term behavior must be explicitly defined")
		}
	case TermReusable:
		if a.StartsAt.IsZero() || !a.EndsAt.After(a.StartsAt) || a.Consumed != 0 {
			return 0, errors.New("invalid reusable license term or consumed balance")
		}
	default:
		return 0, errors.New("unknown license policy")
	}
	// Subtract individually to avoid integer overflow with untrusted balances.
	free := a.Quantity
	for _, used := range []int{a.Reserved, a.Active, a.Consumed} {
		if used > free {
			return 0, errors.New("license allocation exceeds purchased quantity")
		}
		free -= used
	}
	if a.Policy == TermReusable && (now.Before(a.StartsAt) || !now.Before(a.EndsAt)) {
		return 0, nil
	}
	return free, nil
}
