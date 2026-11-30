package platpro

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/UnlockedLabs/unlocked-contracts/providerplatforms"
	"gorm.io/gorm"

	"unlocked-platform-provider/internal/providers"
	"unlocked-platform-provider/internal/providers/canvas"
)

// Platform states, as Provider Platforms defined them.
const (
	stateEnabled  = "enabled"
	stateDisabled = "disabled"
	stateArchived = "archived"
)

// platform is a row of provider_platforms, with Provider Platforms' columns.
// AccessKey holds the decrypted key once loaded through loadPlatforms; it is
// never logged or returned to a caller, and a loaded platform is never saved
// back whole, so the decrypted key can't reach the table.
type platform struct {
	ID                     uint                           `gorm:"primaryKey" json:"id"`
	CreatedAt              time.Time                      `json:"created_at"`
	UpdatedAt              time.Time                      `json:"updated_at"`
	DeletedAt              gorm.DeletedAt                 `json:"-"`
	Type                   providerplatforms.ProviderType `gorm:"column:type" json:"type"`
	Name                   string                         `gorm:"column:name" json:"name"`
	AccountID              string                         `gorm:"column:account_id" json:"account_id"`
	AccessKey              string                         `gorm:"column:access_key" json:"-"`
	BaseURL                string                         `gorm:"column:base_url" json:"base_url"`
	State                  string                         `gorm:"column:state" json:"state"`
	ExternalAuthProviderID string                         `gorm:"column:external_auth_provider_id" json:"external_auth_provider_id"`
	CreateUserID           *uint                          `json:"create_user_id"`
	UpdateUserID           *uint                          `json:"update_user_id"`
	// OidcID is the platform's sign-on client in oidc_clients, 0 when none.
	OidcID uint `gorm:"-" json:"oidc_id"`
}

func (platform) TableName() string { return "provider_platforms" }

// loadPlatforms runs q for platforms (deleted ones excluded) and decrypts each
// access key and trims each base URL, as Provider Platforms' AfterFind did: a
// key that doesn't decrypt is kept as stored.
func (s *server) loadPlatforms(q *gorm.DB) ([]platform, error) {
	var list []platform
	if err := q.Find(&list).Error; err != nil {
		return nil, err
	}
	for i := range list {
		if key, err := decryptAccessKey(s.AppKey, list[i].AccessKey); err == nil {
			list[i].AccessKey = strings.TrimSpace(key)
		}
		list[i].BaseURL = strings.TrimSpace(list[i].BaseURL)
	}
	return list, nil
}

// activePlatforms is every enabled platform, by ID.
func (s *server) activePlatforms(ctx context.Context) (map[uint]platform, error) {
	list, err := s.loadPlatforms(s.DB.WithContext(ctx).Where("state = ?", stateEnabled))
	if err != nil {
		return nil, fmt.Errorf("list active platforms: %w", err)
	}
	out := make(map[uint]platform, len(list))
	for _, p := range list {
		out[p.ID] = p
	}
	return out, nil
}

// enabledPlatform returns platform id when it exists and is enabled.
func (s *server) enabledPlatform(ctx context.Context, id uint) (platform, error) {
	if id == 0 {
		return platform{}, fail("Invalid provider")
	}
	p, ok, err := s.anyPlatform(ctx, id)
	if err != nil {
		return platform{}, err
	}
	if !ok || p.State != stateEnabled {
		return platform{}, fail("Enabled provider not found")
	}
	return p, nil
}

// anyPlatform returns platform id whether or not it is enabled; ok is false
// when it doesn't exist or was deleted.
func (s *server) anyPlatform(ctx context.Context, id uint) (platform, bool, error) {
	list, err := s.loadPlatforms(s.DB.WithContext(ctx).Where("id = ?", id))
	if err != nil {
		return platform{}, false, fmt.Errorf("read platform %d: %w", id, err)
	}
	if len(list) == 0 {
		return platform{}, false, nil
	}
	return list[0], true, nil
}

func pathID(r *http.Request, name string) (uint, bool) {
	n, err := strconv.ParseUint(r.PathValue(name), 10, 32)
	return uint(n), err == nil && n != 0
}

// connector opens this service's connector for p and checks that it supports
// op. Every refusal is a message for the page; nothing about the platform's
// credentials is included.
func (s *server) connector(p platform, op providers.Operation) (providers.Connector, error) {
	if !s.allowedOrigin(p.BaseURL) {
		return nil, fail("This platform's address isn't on this deployment's list of allowed platform addresses. Whoever runs the deployment adds it to UNLOCKED_PLATFORM_PROVIDER_ALLOWED_ORIGINS and restarts the platform provider service.")
	}
	factory, ok := s.Registry.Factory(string(p.Type))
	if !ok {
		return nil, fail("No connector is available for this platform type yet.")
	}
	c, err := factory(providers.Connection{BaseURL: p.BaseURL, AccessKey: p.AccessKey, AccountID: p.AccountID}, s.Transport)
	if err != nil || c == nil {
		return nil, fail("This platform's connection settings are not valid for its connector.")
	}
	if !providers.Supports(c, op) {
		return nil, unsupported(op)
	}
	return c, nil
}

// allowedOrigin reports whether base is on the service's allowed provider
// list, the only addresses a platform's access key may be sent to.
func (s *server) allowedOrigin(base string) bool {
	for _, origin := range s.AllowedOrigins {
		if normalizeBaseURL(base) == normalizeBaseURL(origin) {
			return true
		}
	}
	return false
}

// platformOptions are the connector options every operation on p carries:
// the platform's sign-on provider in the LMS (Canvas's OpenID Connect
// authentication provider, from sign-on registration), when it has one.
func platformOptions(p platform) providers.ProviderOptions {
	options := providers.ProviderOptions{}
	if p.ExternalAuthProviderID != "" {
		options[canvas.OptionAuthenticationProviderID] = p.ExternalAuthProviderID
	}
	return options
}

// require checks a further operation on a connector already opened.
func require(c providers.Connector, op providers.Operation) error {
	if !providers.Supports(c, op) {
		return unsupported(op)
	}
	return nil
}

func unsupported(op providers.Operation) error {
	return fail(fmt.Sprintf("This platform's connector does not support %s yet.", op))
}

// openPlatform is enabledPlatform followed by connector.
func (s *server) openPlatform(ctx context.Context, id uint, op providers.Operation) (platform, providers.Connector, error) {
	p, err := s.enabledPlatform(ctx, id)
	if err != nil {
		return p, nil, err
	}
	c, err := s.connector(p, op)
	return p, c, err
}

// providerFailed logs a connector error and returns msg for the page. Provider
// errors can carry upstream detail, so they are never echoed, as the /v1 API
// never echoes them.
func providerFailed(op providers.Operation, err error, msg string) error {
	var ue userError
	if errors.As(err, &ue) {
		return err
	}
	if errors.Is(err, providers.ErrNotImplemented) {
		return unsupported(op)
	}
	slog.Warn("platform request failed", "operation", op, "error", err)
	return fail(msg)
}
