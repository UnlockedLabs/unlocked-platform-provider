package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/UnlockedLabs/unlocked-contracts/providerplatforms"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers/canvas"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers/kolibri"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/rules"
)

var platformTypes = []providerplatforms.ProviderType{
	providerplatforms.CanvasOSS, providerplatforms.CanvasCloud, providerplatforms.Kolibri,
	providerplatforms.Brightspace, providerplatforms.EssentialEd,
}

var platformStates = []string{stateEnabled, stateDisabled, stateArchived}

// platformInput is the editable part of a platform. Unlike Provider
// Platforms, access keys are never returned and a key that can't be encrypted
// is refused rather than stored in plain text. On update, an empty field
// leaves the stored value alone, as its PATCH did.
type platformInput struct {
	Type      providerplatforms.ProviderType `json:"type"`
	Name      string                         `json:"name"`
	AccountID string                         `json:"account_id"`
	AccessKey string                         `json:"access_key"`
	BaseURL   string                         `json:"base_url"`
	State     string                         `json:"state"`
	// ClearSignIn confirms a new address may clear resident sign-in.
	ClearSignIn bool `json:"clear_sign_in"`
}

func (in *platformInput) clean() {
	in.Name = strings.TrimSpace(in.Name)
	in.AccountID = strings.TrimSpace(in.AccountID)
	in.BaseURL = normalizeBaseURL(in.BaseURL)
	in.State = strings.TrimSpace(in.State)
}

// normalizeBaseURL trims the address and lower-cases its scheme and host, and
// drops a trailing slash, so one platform address is always written one way.
func normalizeBaseURL(raw string) string {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	return strings.TrimRight(u.String(), "/")
}

func (in platformInput) validate() error {
	if in.Type != "" && !slices.Contains(platformTypes, in.Type) {
		return fail("Choose a platform type")
	}
	if in.Type == providerplatforms.Brightspace {
		return fail("Brightspace setup isn't available here yet.")
	}
	if in.State != "" && !slices.Contains(platformStates, in.State) {
		return fail("Choose enabled, disabled or archived")
	}
	if in.BaseURL != "" {
		// The access key travels on every request to this URL.
		if u, err := url.Parse(in.BaseURL); err != nil || u.Scheme != "https" || u.Host == "" {
			return fail("The platform's base URL must use https")
		}
	}
	if len(in.Name) > 255 || len(in.AccountID) > 64 || len(in.BaseURL) > 255 {
		return fail("A platform field is too long")
	}
	return nil
}

func isCanvas(t providerplatforms.ProviderType) bool {
	return t == providerplatforms.CanvasOSS || t == providerplatforms.CanvasCloud
}

var accountLookupTimeout = 8 * time.Second

// accountChoice is a platform account an administrator confirms when adding
// the platform, from those its credentials administer: a Canvas account or a
// Kolibri facility. Nobody types account IDs, and they can't be changed later.
type accountChoice struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// ParentID is a Canvas account's parent; empty for a root account and
	// for a Kolibri facility.
	ParentID string `json:"parent_id"`
}

func hasAccount(t providerplatforms.ProviderType) bool {
	return isCanvas(t) || t == providerplatforms.Kolibri
}

func accountNoun(t providerplatforms.ProviderType) string {
	if t == providerplatforms.Kolibri {
		return "Kolibri facility"
	}
	return "Canvas account"
}

// lookupAccounts lists the accounts in's credentials administer. Credentials
// go only to an allowed provider origin.
func (s *server) lookupAccounts(ctx context.Context, in platformInput) ([]accountChoice, error) {
	if !hasAccount(in.Type) {
		return nil, fail("Only Canvas and Kolibri platforms look up their account")
	}
	if in.BaseURL == "" || in.AccessKey == "" {
		if in.Type == providerplatforms.Kolibri {
			return nil, fail("Enter Kolibri's address and the admin username and password")
		}
		return nil, fail("Enter the platform's base URL and access token")
	}
	if !s.allowedOrigin(in.BaseURL) {
		return nil, fail("This platform's address isn't on this deployment's list of allowed platform addresses. Whoever runs the deployment adds it to UNLOCKED_PLATFORM_PROVIDER_ALLOWED_ORIGINS and restarts the platform provider service.")
	}
	// Shorter than the browser's 10-second request limit, so an unreachable
	// platform is reported here rather than as an aborted request.
	ctx, cancel := context.WithTimeout(ctx, accountLookupTimeout)
	defer cancel()
	if in.Type == providerplatforms.Kolibri {
		facilities, err := kolibri.ListFacilities(ctx, in.BaseURL, in.AccessKey, s.Transport)
		switch {
		case errors.Is(err, kolibri.ErrNoFacility):
			return nil, fail("Kolibri didn't accept this username and password as an administrator of any facility. Use a facility admin account.")
		case err != nil:
			slog.Warn("Kolibri facility lookup failed", "error", err)
			return nil, fail("Kolibri couldn't be reached to look up the facility. Check its address and the admin username and password, and try again.")
		}
		out := []accountChoice{}
		for _, f := range facilities {
			out = append(out, accountChoice{ID: f.ID, Name: f.Name})
		}
		return out, nil
	}
	accounts, err := canvas.ListAccounts(ctx, in.BaseURL, in.AccessKey, s.Transport)
	if errors.Is(err, canvas.ErrAccountsRefused) {
		return nil, fail("Canvas didn't list any accounts for this access token. Use a token from a Canvas account administrator.")
	}
	if err != nil {
		slog.Warn("Canvas account lookup failed", "error", err)
		return nil, fail("Canvas couldn't be reached to look up the account. Check the base URL and try again.")
	}
	out := []accountChoice{}
	for _, a := range accounts {
		out = append(out, accountChoice{ID: a.ID, Name: a.Name, ParentID: a.ParentID})
	}
	return out, nil
}

func (s *server) chooseAccount(ctx context.Context, in platformInput) (string, error) {
	if !hasAccount(in.Type) {
		if in.AccountID != "" {
			return "", fail("This platform's account ID is set from the platform, not entered")
		}
		return "", nil
	}
	accounts, err := s.lookupAccounts(ctx, in)
	if err != nil {
		return "", err
	}
	if in.AccountID == "" {
		return "", fail("Confirm the " + accountNoun(in.Type) + " before adding the platform")
	}
	for _, a := range accounts {
		if a.ID == in.AccountID {
			return a.ID, nil
		}
	}
	if in.Type == providerplatforms.Kolibri {
		return "", fail("That facility isn't one this Kolibri login administers")
	}
	return "", fail("That account isn't one this access token administers")
}

// recheckAccount confirms, before an edit to a Canvas platform's type,
// address or access token is saved, that the platform's account is still one
// the resulting token administers at the resulting address.
func (s *server) recheckAccount(ctx context.Context, existing models.Platform, in platformInput) error {
	after := platformInput{Type: existing.Type, BaseURL: existing.BaseURL, AccessKey: existing.AccessKey}
	if in.Type != "" {
		after.Type = in.Type
	}
	if in.BaseURL != "" {
		after.BaseURL = in.BaseURL
	}
	if in.AccessKey != "" {
		after.AccessKey = in.AccessKey
	}
	if !hasAccount(after.Type) || (after.Type == existing.Type && after.BaseURL == existing.BaseURL && after.AccessKey == existing.AccessKey) {
		return nil
	}
	if existing.AccountID == "" {
		return fail("This platform has no " + accountNoun(after.Type) + ". Add it as a new platform instead.")
	}
	accounts, err := s.lookupAccounts(ctx, after)
	if err != nil {
		return err
	}
	for _, a := range accounts {
		if a.ID == existing.AccountID {
			return nil
		}
	}
	if after.Type == providerplatforms.Kolibri {
		return fail(fmt.Sprintf("This Kolibri login doesn't administer the platform's facility (%s), which can't be changed. Use an admin account of that facility.", existing.AccountID))
	}
	return fail(fmt.Sprintf("This access token doesn't administer the platform's Canvas account (%s), which can't be changed. Use a token from an administrator of that account.", existing.AccountID))
}

func (s *server) handlePlatformAccounts(w http.ResponseWriter, r *http.Request) error {
	var in platformInput
	if !decode(w, r, 16*1024, &in) {
		return fail("Invalid platform")
	}
	in.clean()
	if err := in.validate(); err != nil {
		return err
	}
	accounts, err := s.lookupAccounts(r.Context(), in)
	if err != nil {
		return err
	}
	writeData(w, http.StatusOK, accounts)
	return nil
}

// pageMeta is Provider Platforms' pagination block, which UnlockEd's pages
// read.
type pageMeta struct {
	CurrentPage int   `json:"current_page"`
	LastPage    int   `json:"last_page"`
	PerPage     int   `json:"per_page"`
	Total       int64 `json:"total"`
}

// pageParams reads page and per_page as Provider Platforms did: page 1 and
// 20 per page by default. per_page is capped at 100.
func pageParams(r *http.Request) (page, perPage int) {
	page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || page < 1 {
		page = 1
	}
	perPage, err = strconv.Atoi(r.URL.Query().Get("per_page"))
	if err != nil || perPage < 1 {
		perPage = 20
	}
	return page, min(perPage, 100)
}

func writePage(w http.ResponseWriter, data any, page, perPage int, total int64) {
	last := int((total + int64(perPage) - 1) / int64(perPage))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{"message": "", "data": data, "meta": pageMeta{CurrentPage: page, LastPage: last, PerPage: perPage, Total: total}})
}

func (s *server) handlePlatforms(w http.ResponseWriter, r *http.Request) error {
	page, perPage := pageParams(r)
	list, total, err := s.store.GetPlatformsPage(r.Context(), (page-1)*perPage, perPage)
	if err != nil {
		return err
	}
	writePage(w, s.openKeys(list), page, perPage, total)
	return nil
}

func (s *server) platformByPath(r *http.Request) (models.Platform, error) {
	id, ok := pathID(r, "id")
	if !ok {
		return models.Platform{}, fail("Invalid platform")
	}
	p, found, err := s.anyPlatform(r.Context(), id)
	if err != nil {
		return models.Platform{}, err
	}
	if !found {
		return models.Platform{}, missing("Platform not found")
	}
	return p, nil
}

func (s *server) handlePlatform(w http.ResponseWriter, r *http.Request) error {
	p, err := s.platformByPath(r)
	if err != nil {
		return err
	}
	writeData(w, http.StatusOK, p)
	return nil
}

func (s *server) handlePlatformCreate(w http.ResponseWriter, r *http.Request) error {
	var in platformInput
	if !decode(w, r, 16*1024, &in) {
		return fail("Invalid platform")
	}
	in.clean()
	if in.Type == "" || in.Name == "" || in.BaseURL == "" || in.State == "" {
		return fail("Enter the platform's type, name, base URL and state")
	}
	if err := in.validate(); err != nil {
		return err
	}
	account, err := s.chooseAccount(r.Context(), in)
	if err != nil {
		return err
	}
	key, err := encryptAccessKey(s.AppKey, in.AccessKey)
	if err != nil {
		return fmt.Errorf("encrypt access key: %w", err)
	}
	actor := callerClaims(r).UserID
	p := models.Platform{
		Type: in.Type, Name: in.Name, AccountID: account,
		AccessKey: key, BaseURL: in.BaseURL, State: in.State, CreateUserID: &actor,
	}
	if err := rules.CreatePlatform(r.Context(), s.store, &p); err != nil {
		return err
	}
	s.requestPlatformCheck(r.Context(), p.ID)
	created, _, err := s.anyPlatform(r.Context(), p.ID)
	if err != nil {
		return err
	}
	writeData(w, http.StatusCreated, created)
	return nil
}

func (s *server) handlePlatformUpdate(w http.ResponseWriter, r *http.Request) error {
	existing, err := s.platformByPath(r)
	if err != nil {
		return err
	}
	var in platformInput
	if !decode(w, r, 16*1024, &in) {
		return fail("Invalid platform")
	}
	in.clean()
	if err := in.validate(); err != nil {
		return err
	}
	actor := callerClaims(r).UserID
	changes := map[string]any{"update_user_id": actor, "updated_at": time.Now()}
	set := func(column, value string) {
		if value != "" {
			changes[column] = value
		}
	}
	set("type", string(in.Type))
	set("name", in.Name)
	set("base_url", in.BaseURL)
	set("state", in.State)
	// The account scopes every course and account link recorded for the
	// platform, so it is fixed once the platform exists.
	if in.AccountID != "" && in.AccountID != existing.AccountID {
		return fail("A platform's account ID can't be changed")
	}
	if in.AccessKey != "" && in.AccessKey != existing.AccessKey {
		key, err := encryptAccessKey(s.AppKey, in.AccessKey)
		if err != nil {
			return fmt.Errorf("encrypt access key: %w", err)
		}
		changes["access_key"] = key
	}
	update := func() error {
		// Warned before Canvas is asked anything.
		clearSignIn, err := s.addressClearsSignIn(r.Context(), existing, in)
		if err != nil {
			return err
		}
		if err := s.recheckAccount(r.Context(), existing, in); err != nil {
			return err
		}
		return rules.UpdatePlatform(r.Context(), s.store, existing, in.BaseURL, changes, clearSignIn)
	}
	if in.BaseURL != "" && in.BaseURL != normalizeBaseURL(existing.BaseURL) {
		// A new address isn't saved while sign-in is being set up, which
		// would name the old one; whether sign-in is set up is read again
		// under the lock.
		err = s.store.TryWithSignOnLock(r.Context(), existing.ID, func() error {
			if existing, err = s.platformByPath(r); err != nil {
				return err
			}
			return update()
		})
	} else {
		err = update()
	}
	if err != nil {
		return err
	}
	s.requestPlatformCheck(r.Context(), existing.ID)
	updated, _, err := s.anyPlatform(r.Context(), existing.ID)
	if err != nil {
		return err
	}
	writeData(w, http.StatusOK, updated)
	return nil
}

// addressClearsSignIn reports whether saving in clears p's resident sign-in.
// A new address does when sign-in is set up: its SAML settings name the old
// one. That needs the person's confirmation first, so a save without it is
// refused with the warning, which the page shows to confirm.
func (s *server) addressClearsSignIn(ctx context.Context, p models.Platform, in platformInput) (bool, error) {
	if in.BaseURL == "" || in.BaseURL == normalizeBaseURL(p.BaseURL) {
		return false, nil
	}
	_, found, err := s.store.GetSAMLServiceProvider(ctx, p.ID)
	if err != nil {
		return false, err
	}
	if !found && p.ExternalAuthProviderID == "" {
		return false, nil
	}
	if in.ClearSignIn {
		return true, nil
	}
	again := "you enter its new SAML settings and signing certificate in Platform Setup. Get them from the platform's vendor first."
	if c, err := s.connector(p, providers.OpCheckConfiguration); err == nil {
		if _, registrar := c.(providers.SAMLRegistrar); registrar {
			again = "you set up resident sign-in again in Platform Setup."
		}
	}
	return false, confirmFirst("Changing the platform address clears resident sign-in for \"" + p.Name + "\". Residents can't open its courses until " + again)
}

func (s *server) handlePlatformDelete(w http.ResponseWriter, r *http.Request) error {
	p, err := s.platformByPath(r)
	if err != nil {
		return err
	}
	if err := s.store.DeletePlatform(r.Context(), p.ID); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
