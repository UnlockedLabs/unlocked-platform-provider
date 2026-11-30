package kolibri

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"unlocked-platform-provider/internal/providers"
)

// A resident's Kolibri account:
//
//	username    "ue" + the resident's UnlockEd user number
//	full name   the resident's name
//	Identifier  "unlocked:" + the resident's permanent UnlockEd sign-in ID
//
// The Identifier is what the sign-in add-on and this connector find the
// account by; the username is only a label that always fits Kolibri's rules
// (letters, digits and underscores, at most 30 characters).
const (
	markerPrefix   = "unlocked:"
	usernamePrefix = "ue"
	// maxFullName is Kolibri's full_name column length.
	maxFullName = 120
)

// residentIdentity is an UnlockEd login identity (a Kratos UUID).
var residentIdentity = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// userNumber is an UnlockEd user number. Twenty digits keeps "ue" + number
// within Kolibri's 30-character limit.
var userNumber = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)

// account is a Kolibri facility user as the API lists it.
type account struct {
	ID          string `json:"id"`
	Username    string `json:"username"`
	FullName    string `json:"full_name"`
	Facility    string `json:"facility"`
	IDNumber    string `json:"id_number"`
	IsSuperuser bool   `json:"is_superuser"`
	Roles       []struct {
		Kind string `json:"kind"`
	} `json:"roles"`
}

// resident reports whether a is an account this connector may treat as a
// resident's: a plain learner in this facility carrying an UnlockEd ID.
func (a account) resident(facility string) bool {
	return kolibriID.MatchString(a.ID) && a.Facility == facility && strings.HasPrefix(a.IDNumber, markerPrefix) && len(a.Roles) == 0 && !a.IsSuperuser
}

func (a account) user(facility string) providers.User {
	return providers.User{ID: a.ID, Username: a.Username, FirstName: a.FullName, Active: a.resident(facility)}
}

// scan lists the facility's accounts and returns those carrying marker and
// the one named username, if any. Kolibri can't filter by Identifier, and an
// administrator may have renamed an account, so every account is read.
func (c *Client) scan(ctx context.Context, marker, username string) ([]account, *account, error) {
	var marked []account
	var named *account
	err := pages(ctx, c, "/api/auth/facilityuser/?member_of="+c.facility, func(a account) {
		if a.IDNumber == marker {
			marked = append(marked, a)
		}
		if username != "" && strings.EqualFold(a.Username, username) {
			n := a
			named = &n
		}
	})
	return marked, named, err
}

// StudentByIdentity returns the account carrying the resident's UnlockEd ID.
func (c *Client) StudentByIdentity(ctx context.Context, identity string) (providers.User, bool, error) {
	if !residentIdentity.MatchString(identity) {
		return providers.User{}, false, errors.New("Invalid resident identity")
	}
	marked, _, err := c.scan(ctx, markerPrefix+identity, "")
	switch {
	case err != nil:
		return providers.User{}, false, err
	case len(marked) == 0:
		return providers.User{}, false, nil
	case len(marked) > 1:
		return providers.User{}, false, errSeveral
	}
	return marked[0].user(c.facility), true, nil
}

var errSeveral = errors.New("Several Kolibri accounts carry this resident's UnlockEd ID. Review them in Kolibri; the resident can't sign in until only one does.")

// CreateStudent returns the resident's Kolibri account, creating it if there
// is none. A random password is set and never kept; residents sign in only
// through UnlockEd. An existing account that isn't a plain learner, or a
// username already taken by another account, is left for review.
func (c *Client) CreateStudent(ctx context.Context, r providers.StudentRequest) (providers.ProvisionedUser, error) {
	identity := r.ExternalID
	name := strings.TrimSpace(r.DisplayName)
	if name == "" {
		name = strings.TrimSpace(strings.TrimSpace(r.FirstName) + " " + strings.TrimSpace(r.LastName))
	}
	if !residentIdentity.MatchString(identity) || !userNumber.MatchString(r.UserNumber) || name == "" {
		return providers.ProvisionedUser{}, errors.New("Resident identity, UnlockEd user number and name are required")
	}
	marker, username := markerPrefix+identity, usernamePrefix+r.UserNumber
	marked, named, err := c.scan(ctx, marker, username)
	if err != nil {
		return providers.ProvisionedUser{}, err
	}
	if len(marked) > 0 {
		return existing(marked, c.facility)
	}
	if named != nil {
		return providers.ProvisionedUser{}, errors.New("Another Kolibri account already uses the username " + username + ". Review it in Kolibri before enrolling the resident.")
	}
	password, err := unusablePassword()
	if err != nil {
		return providers.ProvisionedUser{}, err
	}
	body := map[string]any{"username": username, "full_name": truncate(name, maxFullName), "password": password, "facility": c.facility, "id_number": marker}
	status, _, err := c.call(ctx, http.MethodPost, "/api/auth/facilityuser/", body)
	if err == nil && status == http.StatusForbidden {
		return providers.ProvisionedUser{}, errForbidden
	}
	if err == nil && !settledByReading(status) {
		return providers.ProvisionedUser{}, errors.New("Kolibri didn't create the resident's account")
	}
	// A lost response, a server error, or a 400 from an account created
	// meanwhile is settled by reading back.
	if marked, _, err = c.scan(ctx, marker, ""); err != nil {
		return providers.ProvisionedUser{}, err
	}
	if len(marked) == 0 {
		return providers.ProvisionedUser{}, errors.New("Kolibri account creation was not confirmed")
	}
	return existing(marked, c.facility)
}

// existing returns the one account carrying the resident's ID, if it can be
// used.
func existing(marked []account, facility string) (providers.ProvisionedUser, error) {
	if len(marked) > 1 {
		return providers.ProvisionedUser{}, errSeveral
	}
	if !marked[0].resident(facility) {
		return providers.ProvisionedUser{}, errors.New("The Kolibri account carrying this resident's UnlockEd ID has an admin or coach role. Review it in Kolibri.")
	}
	return providers.ProvisionedUser{ID: marked[0].ID}, nil
}

// residentAccount reads one account and checks it is a resident's.
func (c *Client) residentAccount(ctx context.Context, id string) error {
	var a account
	found, err := c.getJSON(ctx, "/api/auth/facilityuser/"+id+"/", &a)
	if err != nil {
		return err
	}
	if !found || a.ID != id || !a.resident(c.facility) {
		return errors.New("The resident's Kolibri account isn't a learner account UnlockEd created in this facility")
	}
	return nil
}

// unusablePassword is a random password nobody is told.
func unusablePassword() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// truncate shortens s to at most n characters.
func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return strings.TrimSpace(string([]rune(s)[:n]))
}
