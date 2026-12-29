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

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

// markerPrefix starts the Identifier a resident's account is found by,
// followed by their UnlockEd sign-in ID. The username, usernamePrefix + user
// number, is only a label that always fits Kolibri's 30-character rules.
const (
	markerPrefix   = "unlocked:"
	usernamePrefix = "ue"
	maxFullName    = 120
)

var residentIdentity = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

var userNumber = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)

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

// resident reports whether a is a plain learner in this facility carrying an
// UnlockEd ID, the only accounts this connector may change.
func (a account) resident(facility string) bool {
	return kolibriID.MatchString(a.ID) && a.Facility == facility && strings.HasPrefix(a.IDNumber, markerPrefix) && len(a.Roles) == 0 && !a.IsSuperuser
}

// scan returns the accounts carrying marker and the one named username.
// Kolibri can't filter by Identifier, so every account is read.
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

var errSeveral = errors.New("Several Kolibri accounts carry this resident's UnlockEd ID. Review them in Kolibri; the resident can't sign in until only one does.")

// CreateStudent returns the resident's account, creating it with a random
// password nobody keeps. An account that isn't a plain learner, or a username
// another account took, is left for review.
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
	if marked, _, err = c.scan(ctx, marker, ""); err != nil {
		return providers.ProvisionedUser{}, err
	}
	if len(marked) == 0 {
		return providers.ProvisionedUser{}, errors.New("Kolibri account creation was not confirmed")
	}
	return existing(marked, c.facility)
}

func existing(marked []account, facility string) (providers.ProvisionedUser, error) {
	if len(marked) > 1 {
		return providers.ProvisionedUser{}, errSeveral
	}
	if !marked[0].resident(facility) {
		return providers.ProvisionedUser{}, errors.New("The Kolibri account carrying this resident's UnlockEd ID has an admin or coach role. Review it in Kolibri.")
	}
	return providers.ProvisionedUser{ID: marked[0].ID}, nil
}

// AdoptStudent takes over an account Provider Platforms created: it saved
// the ID with dashes, and set the Identifier to the resident's UnlockEd user
// number and the username to their UnlockEd username. Only a plain learner
// carrying both of r's is given r's marker; its username stays, since a
// launch signs in with whatever username the account has.
func (c *Client) AdoptStudent(ctx context.Context, stored string, r providers.StudentRequest) (providers.ProvisionedUser, error) {
	id := strings.ToLower(strings.ReplaceAll(stored, "-", ""))
	if !kolibriID.MatchString(id) || !residentIdentity.MatchString(r.ExternalID) || !userNumber.MatchString(r.UserNumber) || r.Username == "" {
		return providers.ProvisionedUser{}, errors.New("Invalid Kolibri account link")
	}
	marker := markerPrefix + r.ExternalID
	a, err := c.account(ctx, id)
	if err != nil {
		return providers.ProvisionedUser{}, err
	}
	if len(a.Roles) > 0 || a.IsSuperuser || strings.EqualFold(a.Username, c.username) {
		return providers.ProvisionedUser{}, providers.ErrAccountNotLearner
	}
	if a.IDNumber == marker {
		return providers.ProvisionedUser{ID: id}, nil
	}
	if a.IDNumber != r.UserNumber || a.Username != r.Username {
		return providers.ProvisionedUser{}, providers.ErrAccountNotResidents
	}
	marked, _, err := c.scan(ctx, marker, "")
	if err != nil {
		return providers.ProvisionedUser{}, err
	}
	if len(marked) > 0 {
		return providers.ProvisionedUser{}, errSeveral
	}
	status, _, err := c.call(ctx, http.MethodPatch, "/api/auth/facilityuser/"+id+"/", map[string]string{"id_number": marker})
	if err == nil && status == http.StatusForbidden {
		return providers.ProvisionedUser{}, errForbidden
	}
	if err == nil && !settledByReading(status) {
		return providers.ProvisionedUser{}, errors.New("Kolibri didn't take the resident's account over")
	}
	if a, err = c.account(ctx, id); err != nil {
		return providers.ProvisionedUser{}, err
	}
	if a.IDNumber != marker || !a.resident(c.facility) {
		return providers.ProvisionedUser{}, errors.New("Kolibri didn't confirm taking the resident's account over")
	}
	return providers.ProvisionedUser{ID: id}, nil
}

// account reads the facility's account id; one elsewhere, or none, isn't the
// resident's.
func (c *Client) account(ctx context.Context, id string) (account, error) {
	var a account
	found, err := c.getJSON(ctx, "/api/auth/facilityuser/"+id+"/", &a)
	if err != nil {
		return account{}, err
	}
	if !found || a.ID != id || a.Facility != c.facility {
		return account{}, providers.ErrAccountNotResidents
	}
	return a, nil
}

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

func unusablePassword() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return strings.TrimSpace(string([]rune(s)[:n]))
}
