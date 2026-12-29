package handlers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/crewjam/saml"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

const metadataRefresh = 6 * time.Hour

// outsideCallTimeout bounds each call made to read a platform's metadata, so
// Platform Setup answers within its 30-second request limit.
const outsideCallTimeout = 8 * time.Second

const maxMetadataBytes = 1 << 20

var errMetadataNotAllowed = errors.New("That metadata URL isn't on this deployment's list of allowed platform addresses. Whoever runs the deployment adds its address (for example https://app.essentialed.com) to UNLOCKED_PLATFORM_PROVIDER_ALLOWED_ORIGINS and restarts the platform provider service.")

func validMetadataURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.Fragment == "" && len(raw) <= 2048
}

func (s *server) allowedMetadataURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	want := strings.ToLower(u.Scheme + "://" + u.Host)
	for _, origin := range s.AllowedOrigins {
		o, err := url.Parse(strings.TrimSpace(origin))
		if err == nil && o.Host != "" && strings.ToLower(o.Scheme+"://"+o.Host) == want {
			return true
		}
	}
	return false
}

// readSPSigningCertificates returns the signing certificates (base64 DER) in
// the metadata at metadataURL, after checking that it is for entityID and
// lists acsURL as an HTTP-POST assertion consumer service.
func (s *server) readSPSigningCertificates(ctx context.Context, metadataURL, entityID, acsURL string) ([]string, error) {
	if !validMetadataURL(metadataURL) {
		return nil, fail("Enter the platform's HTTPS SAML metadata URL")
	}
	if !s.allowedMetadataURL(metadataURL) {
		return nil, fail(errMetadataNotAllowed.Error())
	}
	ctx, cancel := context.WithTimeout(ctx, outsideCallTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, metadataURL, nil)
	if err != nil {
		return nil, fail("Enter the platform's HTTPS SAML metadata URL")
	}
	req.Header.Set("Accept", "application/samlmetadata+xml, application/xml, text/xml")
	client := &http.Client{Transport: s.Transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		slog.Info("SAML metadata read failed", "url", metadataURL, "error", err)
		return nil, fail("UnlockEd couldn't read the platform's SAML metadata at that URL")
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadataBytes+1))
	if err != nil || resp.StatusCode != http.StatusOK || len(body) > maxMetadataBytes {
		slog.Info("SAML metadata read failed", "url", metadataURL, "status", resp.StatusCode, "error", err)
		return nil, fail("UnlockEd couldn't read the platform's SAML metadata at that URL")
	}
	return spSigningCertificates(body, entityID, acsURL)
}

func spSigningCertificates(doc []byte, entityID, acsURL string) ([]string, error) {
	var ed saml.EntityDescriptor
	if err := xml.Unmarshal(doc, &ed); err != nil || len(ed.SPSSODescriptors) == 0 {
		return nil, fail("That URL doesn't return a SAML service provider's metadata")
	}
	if ed.EntityID != entityID {
		return nil, fail(fmt.Sprintf("That metadata is for entity ID %q, not the entity ID entered", ed.EntityID))
	}
	acsListed := false
	certs := []string{}
	seen := map[string]bool{}
	for _, sp := range ed.SPSSODescriptors {
		for _, acs := range sp.AssertionConsumerServices {
			if acs.Binding == saml.HTTPPostBinding && acs.Location == acsURL {
				acsListed = true
			}
		}
		for _, key := range sp.KeyDescriptors {
			if key.Use != "" && key.Use != "signing" {
				continue
			}
			for _, c := range key.KeyInfo.X509Data.X509Certificates {
				data := strings.Join(strings.Fields(c.Data), "")
				der, err := base64.StdEncoding.DecodeString(data)
				if err != nil {
					return nil, fail("The platform's metadata has a signing certificate UnlockEd can't read")
				}
				if _, err := x509.ParseCertificate(der); err != nil {
					return nil, fail("The platform's metadata has a signing certificate UnlockEd can't read")
				}
				if !seen[data] {
					seen[data] = true
					certs = append(certs, data)
				}
			}
		}
	}
	if !acsListed {
		return nil, fail("That metadata doesn't list the ACS URL entered")
	}
	if len(certs) == 0 {
		return nil, fail("That metadata has no signing certificate")
	}
	return certs, nil
}

// refreshSPMetadata re-reads each platform's metadata that is due, so a
// signing certificate the platform replaces is followed without anyone
// re-entering it. A failed read keeps the stored certificates.
func (s *server) refreshSPMetadata(ctx context.Context) {
	due, err := s.store.GetSAMLServiceProvidersDue(ctx, time.Now().Add(-metadataRefresh))
	if err != nil {
		slog.Warn("SAML metadata refresh: list platforms", "error", err)
		return
	}
	for _, sp := range due {
		now := time.Now()
		updates := map[string]any{"metadata_tried_at": now}
		certs, err := s.readSPSigningCertificates(ctx, sp.MetadataURL, sp.EntityID, sp.ACSURL)
		if err != nil {
			slog.Warn("SAML metadata refresh failed; keeping the stored signing certificates", "provider_id", sp.ProviderID, "url", sp.MetadataURL, "error", err)
		} else {
			updates["signing_certificates"] = strings.Join(certs, "\n")
			updates["metadata_read_at"] = now
		}
		if err := s.store.UpdateSAMLServiceProviderMetadata(ctx, sp, updates); err != nil {
			slog.Warn("SAML metadata refresh: save", "provider_id", sp.ProviderID, "error", err)
		}
	}
}

// spKeyDescriptors are the platform's signing certificates not expired at
// now. crewjam doesn't check a certificate's dates on a redirect-signed
// request, so an expired one is left out here.
func spKeyDescriptors(sp models.SAMLServiceProvider, now time.Time) []saml.KeyDescriptor {
	keys := []saml.KeyDescriptor{}
	for _, c := range strings.Fields(sp.SigningCertificates) {
		der, err := base64.StdEncoding.DecodeString(c)
		if err != nil {
			continue
		}
		if cert, err := x509.ParseCertificate(der); err != nil || !now.Before(cert.NotAfter) {
			continue
		}
		keys = append(keys, saml.KeyDescriptor{Use: "signing", KeyInfo: saml.KeyInfo{X509Data: saml.X509Data{X509Certificates: []saml.X509Certificate{{Data: c}}}}})
	}
	return keys
}

const maxPastedCertificates = 4

// parseSigningCertificates accepts PEM blocks or one bare base64 DER
// certificate, and returns each as base64 DER, as metadata's are stored.
func parseSigningCertificates(raw string) ([]string, error) {
	const unreadable = "That isn't a certificate UnlockEd can read. Choose the signing certificate file (.crt or .pem) the platform sent."
	var ders [][]byte
	rest := []byte(strings.TrimSpace(raw))
	if bytes.HasPrefix(rest, []byte("-----BEGIN")) {
		for len(bytes.TrimSpace(rest)) > 0 {
			var block *pem.Block
			block, rest = pem.Decode(rest)
			if block == nil || block.Type != "CERTIFICATE" {
				return nil, fail(unreadable)
			}
			ders = append(ders, block.Bytes)
		}
	} else {
		der, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(raw), ""))
		if err != nil {
			return nil, fail(unreadable)
		}
		ders = append(ders, der)
	}
	if len(ders) == 0 || len(ders) > maxPastedCertificates {
		return nil, fail(unreadable)
	}
	certs := []string{}
	seen := map[string]bool{}
	for _, der := range ders {
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, fail(unreadable)
		}
		if time.Now().After(cert.NotAfter) {
			return nil, fail("That signing certificate expired on " + cert.NotAfter.Format("January 2, 2006"))
		}
		data := base64.StdEncoding.EncodeToString(der)
		if !seen[data] {
			seen[data] = true
			certs = append(certs, data)
		}
	}
	return certs, nil
}

func certificateSummaries(stored string) []map[string]any {
	out := []map[string]any{}
	for _, c := range strings.Fields(stored) {
		der, err := base64.StdEncoding.DecodeString(c)
		if err != nil {
			continue
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			continue
		}
		sum := sha256.Sum256(der)
		hexes := make([]string, len(sum))
		for i, b := range sum {
			hexes[i] = fmt.Sprintf("%02X", b)
		}
		out = append(out, map[string]any{"sha256": strings.Join(hexes, ":"), "expires": cert.NotAfter})
	}
	return out
}
