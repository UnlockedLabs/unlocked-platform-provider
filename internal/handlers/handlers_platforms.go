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
	"gorm.io/gorm"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers/canvas"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers/kolibri"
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
	// LMS is reported here rather than as an aborted request.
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

// refuseDuplicate refuses a platform at the same address and account as
// another one, which also stops a retried add from saving a second copy. It
// locks platform writes for the rest of tx, so two saves can't both pass.
func refuseDuplicate(tx *gorm.DB, self uint, baseURL, account string) error {
	if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended('provider-platforms-write',0))").Error; err != nil {
		return err
	}
	var n int64
	err := tx.Model(&models.Platform{}).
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

func withOidcIDs(db *gorm.DB, list []models.Platform) error {
	if len(list) == 0 {
		return nil
	}
	ids := make([]uint, len(list))
	for i, p := range list {
		ids[i] = p.ID
	}
	var clients []models.OIDCClient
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
	db := s.DB.WithContext(r.Context())
	q := db.Model(&models.Platform{})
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
		return models.Platform{}, fail("Platform not found")
	}
	return p, nil
}

func (s *server) handlePlatform(w http.ResponseWriter, r *http.Request) error {
	p, err := s.platformByPath(r)
	if err != nil {
		return err
	}
	list := []models.Platform{p}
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
		return tx.Model(&models.Platform{}).Where("id = ?", existing.ID).Updates(changes).Error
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
	if err := s.DB.WithContext(r.Context()).Delete(&models.Platform{}, p.ID).Error; err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
