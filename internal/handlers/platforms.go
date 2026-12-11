package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers/canvas"
)

// Platform states, as Provider Platforms defined them.
const (
	stateEnabled  = "enabled"
	stateDisabled = "disabled"
	stateArchived = "archived"
)

// openKeys decrypts each platform's access key and trims each base URL, as
// Provider Platforms' AfterFind did: a key that doesn't decrypt is kept as
// stored.
func (s *server) openKeys(list []models.Platform) []models.Platform {
	for i := range list {
		if key, err := decryptAccessKey(s.AppKey, list[i].AccessKey); err == nil {
			list[i].AccessKey = strings.TrimSpace(key)
		}
		list[i].BaseURL = strings.TrimSpace(list[i].BaseURL)
	}
	return list
}

func (s *server) activePlatforms(ctx context.Context) (map[uint]models.Platform, error) {
	list, err := s.store.GetPlatformsByState(ctx, stateEnabled)
	if err != nil {
		return nil, fmt.Errorf("list active platforms: %w", err)
	}
	out := make(map[uint]models.Platform, len(list))
	for _, p := range s.openKeys(list) {
		out[p.ID] = p
	}
	return out, nil
}

func (s *server) enabledPlatform(ctx context.Context, id uint) (models.Platform, error) {
	if id == 0 {
		return models.Platform{}, fail("Invalid provider")
	}
	p, ok, err := s.anyPlatform(ctx, id)
	if err != nil {
		return models.Platform{}, err
	}
	if !ok || p.State != stateEnabled {
		return models.Platform{}, fail("Enabled provider not found")
	}
	return p, nil
}

// anyPlatform is the platform with its access key opened, and false when
// there is none (or it was deleted).
func (s *server) anyPlatform(ctx context.Context, id uint) (models.Platform, bool, error) {
	p, found, err := s.store.GetPlatformByID(ctx, id)
	if err != nil {
		return models.Platform{}, false, fmt.Errorf("read platform %d: %w", id, err)
	}
	if !found {
		return models.Platform{}, false, nil
	}
	return s.openKeys([]models.Platform{p})[0], true, nil
}

func pathID(r *http.Request, name string) (uint, bool) {
	n, err := strconv.ParseUint(r.PathValue(name), 10, 32)
	return uint(n), err == nil && n != 0
}

// connector opens p's connector and checks that it supports op. Refusals
// never include anything about the platform's credentials.
func (s *server) connector(p models.Platform, op providers.Operation) (providers.Connector, error) {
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
func platformOptions(p models.Platform) providers.ProviderOptions {
	options := providers.ProviderOptions{}
	if p.ExternalAuthProviderID != "" {
		options[canvas.OptionAuthenticationProviderID] = p.ExternalAuthProviderID
	}
	return options
}

func require(c providers.Connector, op providers.Operation) error {
	if !providers.Supports(c, op) {
		return unsupported(op)
	}
	return nil
}

func unsupported(op providers.Operation) error {
	return fail(fmt.Sprintf("This platform's connector does not support %s yet.", op))
}

func (s *server) openPlatform(ctx context.Context, id uint, op providers.Operation) (models.Platform, providers.Connector, error) {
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
	if _, _, ok := pageMessage(err); ok {
		return err
	}
	if errors.Is(err, providers.ErrNotImplemented) {
		return unsupported(op)
	}
	if errors.Is(err, providers.ErrStaffEnrollment) {
		return fail("This resident also has a teacher, TA, designer or observer enrollment in this course on the platform. Remove it there, then try again.")
	}
	slog.Warn("platform request failed", "operation", op, "error", err)
	return fail(msg)
}
