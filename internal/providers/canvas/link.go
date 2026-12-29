package canvas

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

// CheckLinkableAccount checks a Canvas user staff want to link to a
// resident: it must have one login in the account, no account admin role
// and no enrollment but a student's, since the resident would sign in as
// it. It returns that login.
func (a *Adapter) CheckLinkableAccount(ctx context.Context, user string) (providers.LinkableAccount, error) {
	return a.client.linkableAccount(ctx, user)
}

func (c *Client) linkableAccount(ctx context.Context, user string) (providers.LinkableAccount, error) {
	if !numeric.MatchString(user) {
		return providers.LinkableAccount{}, errors.New("invalid Canvas user")
	}
	root, err := c.rootAccount(ctx)
	if err != nil {
		return providers.LinkableAccount{}, err
	}
	logins, err := c.logins(ctx, user)
	if err != nil {
		return providers.LinkableAccount{}, err
	}
	var here []login
	for _, l := range logins {
		if l.Account.String() == root {
			here = append(here, l)
		}
	}
	if len(here) != 1 || !numeric.MatchString(here[0].ID.String()) || here[0].Unique == "" {
		return providers.LinkableAccount{}, providers.ErrAccountNotLinkable
	}
	// An account's admin list leaves out the admins of the accounts above it.
	accounts, err := c.accountChain(ctx)
	if err != nil {
		return providers.LinkableAccount{}, err
	}
	for _, account := range accounts {
		raw, code, err := c.requestJSON(ctx, "GET", "/api/v1/accounts/"+account+"/admins?user_id[]="+url.QueryEscape(user), nil)
		var admins []json.RawMessage
		if err != nil || code != 200 || json.Unmarshal(raw, &admins) != nil {
			return providers.LinkableAccount{}, errors.New("Canvas account roles could not be read")
		}
		if len(admins) > 0 {
			return providers.LinkableAccount{}, providers.ErrStaffEnrollment
		}
	}
	var staff bool
	err = c.getPages(ctx, "/api/v1/users/"+user+"/enrollments?state[]=active&state[]=invited&state[]=inactive&state[]=completed&per_page=100", func(raw []byte) error {
		var rows []struct {
			UserID json.Number `json:"user_id"`
			Type   string      `json:"type"`
		}
		if json.Unmarshal(raw, &rows) != nil {
			return errors.New("invalid enrollment collection")
		}
		for _, r := range rows {
			if r.UserID.String() != user {
				return errors.New("invalid enrollment identity")
			}
			if r.Type != "StudentEnrollment" {
				staff = true
			}
		}
		return nil
	})
	if err != nil {
		return providers.LinkableAccount{}, err
	}
	if staff {
		return providers.LinkableAccount{}, providers.ErrStaffEnrollment
	}
	return providers.LinkableAccount{LoginID: here[0].ID.String(), LoginName: here[0].Unique}, nil
}
