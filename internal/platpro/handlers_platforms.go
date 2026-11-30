package platpro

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
	"gorm.io/gorm"

	"unlocked-platform-provider/internal/providers/canvas"
)

// Platform setup: create, read, update and delete provider_platforms rows.
// Ported from Provider Platforms' handleIndexProviders, handleShowProvider,
// handleCreateProvider, handleUpdateProvider and handleDeleteProvider, with
// these differences:
//   - only system administrators may use them;
//   - access keys are never returned;
//   - Brightspace, whose setup is an OAuth round trip, isn't offered yet;
//   - a key that can't be encrypted is refused rather than stored in plain text;
//   - the account ID is looked up, not entered, and can't be changed;
//   - Kolibri isn't added here: the service adds the deployment's own Kolibri
//     (kolibrideploy.go), and its address and login can't be edited.

var platformTypes = []providerplatforms.ProviderType{
	providerplatforms.CanvasOSS, providerplatforms.CanvasCloud, providerplatforms.Kolibri,
	providerplatforms.Brightspace, providerplatforms.EssentialEd,
}

var platformStates = []string{stateEnabled, stateDisabled, stateArchived}

// platformInput is the editable part of a platform. On update, an empty field
// leaves the stored value alone, as Provider Platforms' PATCH did.
type platformInput struct {
	Type      providerplatforms.ProviderType `json:"type"`
	Name      string                         `json:"name"`
	AccountID string                         `json:"account_id"`
	AccessKey string                         `json:"access_key"`
	BaseURL   string                         `json:"base_url"`
	State     string                         `json:"state"`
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

// validate checks the fields that are set.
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

// Account IDs are the platform's account inside the LMS. Nobody types them:
// for Canvas the service looks up the accounts the access token administers;
// the administrator confirms one from that list (it can't be changed later),
// and the service checks it is still on the list when saving. The
// deployment's Kolibri gets its facility the same way, without an
// administrator (kolibrideploy.go). Other types set theirs from the LMS as
// their connectors are added.

// accountLookupTimeout bounds one Canvas account or Kolibri facility lookup.
var accountLookupTimeout = 8 * time.Second

// lookupAccounts lists the Canvas accounts in's access token administers.
// The token goes only to an allowed provider origin.
func (s *server) lookupAccounts(ctx context.Context, in platformInput) ([]canvas.Account, error) {
	if !isCanvas(in.Type) {
		return nil, fail("Only Canvas platforms look up their account")
	}
	if in.BaseURL == "" || in.AccessKey == "" {
		return nil, fail("Enter the platform's base URL and access token")
	}
	if !s.allowedOrigin(in.BaseURL) {
		return nil, fail("This platform's address isn't on this deployment's list of allowed platform addresses. Whoever runs the deployment adds it to UNLOCKED_PLATFORM_PROVIDER_ALLOWED_ORIGINS and restarts the platform provider service.")
	}
	// Shorter than the browser's 10-second request limit, so an unreachable
	// LMS is reported here rather than as an aborted request.
	ctx, cancel := context.WithTimeout(ctx, accountLookupTimeout)
	defer cancel()
	accounts, err := canvas.ListAccounts(ctx, in.BaseURL, in.AccessKey, s.Transport)
	if errors.Is(err, canvas.ErrAccountsRefused) {
		return nil, fail("Canvas didn't list any accounts for this access token. Use a token from a Canvas account administrator.")
	}
	if err != nil {
		slog.Warn("Canvas account lookup failed", "error", err)
		return nil, fail("Canvas couldn't be reached to look up the account. Check the base URL and try again.")
	}
	return accounts, nil
}

// chooseAccount returns the account ID a new platform is created with.
func (s *server) chooseAccount(ctx context.Context, in platformInput) (string, error) {
	if !isCanvas(in.Type) {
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
		return "", fail("Confirm the Canvas account before adding the platform")
	}
	for _, a := range accounts {
		if a.ID == in.AccountID {
			return a.ID, nil
		}
	}
	return "", fail("That account isn't one this access token administers")
}

// recheckAccount confirms, before an edit to a Canvas platform's type,
// address or access token is saved, that the platform's account is still one
// the resulting token administers at the resulting address.
func (s *server) recheckAccount(ctx context.Context, existing platform, in platformInput) error {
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
	if !isCanvas(after.Type) || (after.Type == existing.Type && after.BaseURL == existing.BaseURL && after.AccessKey == existing.AccessKey) {
		return nil
	}
	if existing.AccountID == "" {
		return fail("This platform has no Canvas account. Add it as a new platform instead.")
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
	return fail(fmt.Sprintf("This access token doesn't administer the platform's Canvas account (%s), which can't be changed. Use a token from an administrator of that account.", existing.AccountID))
}

// refuseDuplicate refuses a platform at the same address and account as
// another one (except self). Adding the same platform twice is a mistake, and
// it also stops a retried add from saving a second copy. It locks platform
// writes for the rest of tx, so two saves can't both pass the check.
func refuseDuplicate(tx *gorm.DB, self uint, baseURL, account string) error {
	if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended('provider-platforms-write',0))").Error; err != nil {
		return err
	}
	var n int64
	err := tx.Model(&platform{}).
		Where("id <> ? AND lower(rtrim(base_url,'/')) = lower(rtrim(?,'/')) AND coalesce(account_id,'') = ?", self, baseURL, account).
		Count(&n).Error
	if err != nil {
		return err
	}
	if n > 0 {
		return fail("A platform for this address and account already exists")
	}
	return nil
}

// handlePlatformAccounts lists the Canvas accounts a new platform's access
// token administers, for the administrator to choose from. Nothing is stored.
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

// withOidcIDs fills each platform's OidcID from oidc_clients.
func withOidcIDs(db *gorm.DB, list []platform) error {
	if len(list) == 0 {
		return nil
	}
	ids := make([]uint, len(list))
	for i, p := range list {
		ids[i] = p.ID
	}
	var clients []oidcClient
	if err := db.Where("provider_platform_id IN ?", ids).Order("id").Find(&clients).Error; err != nil {
		return err
	}
	byPlatform := map[uint]uint{}
	for _, c := range clients {
		byPlatform[c.ProviderPlatformID] = c.ID
	}
	for i := range list {
		list[i].OidcID = byPlatform[list[i].ID]
	}
	return nil
}

// stateOrder lists enabled platforms first and archived ones last, as
// Provider Platforms' list did.
const stateOrder = "CASE state WHEN 'enabled' THEN 0 WHEN 'archived' THEN 2 ELSE 1 END"

// pageMeta is Provider Platforms' pagination block, which UnlockEd's pages read.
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
	db := s.DB.WithContext(r.Context())
	q := db.Model(&platform{})
	if r.URL.Query().Get("only") == "oidc_enabled" {
		// Platforms residents can get accounts on through sign-on; Kolibri
		// creates its users itself.
		q = q.Where("type <> ? AND EXISTS (SELECT 1 FROM oidc_clients c WHERE c.provider_platform_id = provider_platforms.id AND c.deleted_at IS NULL)", providerplatforms.Kolibri)
	}
	q = q.Session(&gorm.Session{})
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return err
	}
	page, perPage := pageParams(r)
	list, err := s.loadPlatforms(q.Order(stateOrder).Order("id").Offset((page - 1) * perPage).Limit(perPage))
	if err != nil {
		return err
	}
	if err := withOidcIDs(db, list); err != nil {
		return err
	}
	writePage(w, list, page, perPage, total)
	return nil
}

// platformByPath returns the platform named by the {id} path value.
func (s *server) platformByPath(r *http.Request) (platform, error) {
	id, ok := pathID(r, "id")
	if !ok {
		return platform{}, fail("Invalid platform")
	}
	p, found, err := s.anyPlatform(r.Context(), id)
	if err != nil {
		return platform{}, err
	}
	if !found {
		return platform{}, fail("Platform not found")
	}
	return p, nil
}

func (s *server) handlePlatform(w http.ResponseWriter, r *http.Request) error {
	p, err := s.platformByPath(r)
	if err != nil {
		return err
	}
	list := []platform{p}
	if err := withOidcIDs(s.DB.WithContext(r.Context()), list); err != nil {
		return err
	}
	writeData(w, http.StatusOK, list[0])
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
	if in.Type == providerplatforms.Kolibri {
		return fail("Kolibri comes with this deployment and is added to Learning Platforms automatically.")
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
	p := platform{
		Type: in.Type, Name: in.Name, AccountID: account,
		AccessKey: key, BaseURL: in.BaseURL, State: in.State, CreateUserID: &actor,
	}
	err = s.DB.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		if err := refuseDuplicate(tx, 0, p.BaseURL, p.AccountID); err != nil {
			return err
		}
		return tx.Create(&p).Error
	})
	if err != nil {
		return err
	}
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
	if err := kolibriEditAllowed(existing, in); err != nil {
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
	if err := s.recheckAccount(r.Context(), existing, in); err != nil {
		return err
	}
	if in.AccessKey != "" && in.AccessKey != existing.AccessKey {
		key, err := encryptAccessKey(s.AppKey, in.AccessKey)
		if err != nil {
			return fmt.Errorf("encrypt access key: %w", err)
		}
		changes["access_key"] = key
	}
	err = s.DB.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		if in.BaseURL != "" {
			if err := refuseDuplicate(tx, existing.ID, in.BaseURL, existing.AccountID); err != nil {
				return err
			}
		}
		return tx.Model(&platform{}).Where("id = ?", existing.ID).Updates(changes).Error
	})
	if err != nil {
		return err
	}
	updated, _, err := s.anyPlatform(r.Context(), existing.ID)
	if err != nil {
		return err
	}
	writeData(w, http.StatusOK, updated)
	return nil
}

// handlePlatformDelete soft-deletes the platform (deleted_at), as Provider
// Platforms did, so the rows that refer to it keep their history.
func (s *server) handlePlatformDelete(w http.ResponseWriter, r *http.Request) error {
	p, err := s.platformByPath(r)
	if err != nil {
		return err
	}
	if p.Type == providerplatforms.Kolibri {
		return fail("Kolibri comes with this deployment, so it can't be deleted. Disable or archive it instead.")
	}
	if err := s.DB.WithContext(r.Context()).Delete(&platform{}, p.ID).Error; err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// kolibriEditAllowed refuses changes to a Kolibri platform's type, address
// and login, which come from the deployment, and turning another platform
// into Kolibri. Its name and state may change.
func kolibriEditAllowed(existing platform, in platformInput) error {
	if existing.Type != providerplatforms.Kolibri {
		if in.Type == providerplatforms.Kolibri {
			return fail("Kolibri comes with this deployment and is added to Learning Platforms automatically.")
		}
		return nil
	}
	if (in.Type != "" && in.Type != existing.Type) ||
		(in.BaseURL != "" && in.BaseURL != normalizeBaseURL(existing.BaseURL)) ||
		(in.AccessKey != "" && in.AccessKey != existing.AccessKey) {
		return deploymentManaged()
	}
	return nil
}
