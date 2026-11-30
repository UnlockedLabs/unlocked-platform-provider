package canvas

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

// Account is a Canvas account an access token administers.
type Account struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// ParentID is the parent account's ID; empty for a root account.
	ParentID string `json:"parent_id"`
}

// ErrAccountsRefused means Canvas refused to list the token's accounts: the
// token is invalid, or its user isn't an account administrator.
var ErrAccountsRefused = errors.New("Canvas refused to list accounts for this token")

// ListAccounts lists the accounts the access token's user administers
// (GET /api/v1/accounts). It needs no account ID, so it can find the one a new
// platform should use. An empty list is reported as ErrAccountsRefused.
func ListAccounts(ctx context.Context, origin, token string, transport http.RoundTripper) ([]Account, error) {
	c, err := newClient(origin, token, transport)
	if err != nil {
		return nil, err
	}
	out := []Account{}
	err = c.getPages(ctx, "/api/v1/accounts?per_page=100", func(raw []byte) error {
		var batch []struct {
			ID       json.Number  `json:"id"`
			Name     string       `json:"name"`
			ParentID *json.Number `json:"parent_account_id"`
		}
		if json.Unmarshal(raw, &batch) != nil || batch == nil {
			return errors.New("invalid Canvas account collection")
		}
		for _, row := range batch {
			if !numeric.MatchString(row.ID.String()) {
				return errors.New("invalid Canvas account record")
			}
			a := Account{ID: row.ID.String(), Name: strings.TrimSpace(row.Name)}
			if row.ParentID != nil {
				a.ParentID = row.ParentID.String()
			}
			out = append(out, a)
		}
		return nil
	})
	var status statusError
	if errors.As(err, &status) && (status == http.StatusUnauthorized || status == http.StatusForbidden) {
		return nil, ErrAccountsRefused
	}
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, ErrAccountsRefused
	}
	return out, nil
}
