package canvas

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"

	"github.com/crewjam/saml"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

const (
	nameIDUnspecified = "urn:oasis:names:tc:SAML:1.1:nameid-format:unspecified"
	// sigAlg has Canvas sign the sign-in requests it starts, as UnlockEd
	// requires of a platform whose signing certificate it has.
	sigAlg = "http://www.w3.org/2001/04/xmldsig-more#rsa-sha256"
)

// SAMLSubject names the student by their Canvas login's unique ID
// (LoginName, from BindSAMLLogin), which Canvas matches sign-ins on, and
// opens course after sign-in. It isn't the live UnlockEd username: that can
// change after the login was made, and the new name could be another
// login's. The attributes repeat the login name and add the name: Canvas
// checks sign-ins against the SAML schema, which refuses an empty attribute
// list.
func (a *Adapter) SAMLSubject(s providers.SAMLStudent) (providers.SAMLSubject, error) {
	if strings.TrimSpace(s.LoginName) == "" {
		return providers.SAMLSubject{}, errors.New("Canvas students are identified by their Canvas login")
	}
	subject := providers.SAMLSubject{NameID: s.LoginName, NameIDFormat: nameIDUnspecified, Attributes: []providers.SAMLAttribute{{Name: "uid", Values: []string{s.LoginName}}}}
	if s.FirstName != "" {
		subject.Attributes = append(subject.Attributes, providers.SAMLAttribute{Name: "givenName", Values: []string{s.FirstName}})
	}
	if s.LastName != "" {
		subject.Attributes = append(subject.Attributes, providers.SAMLAttribute{Name: "sn", Values: []string{s.LastName}})
	}
	// Canvas opens a relay state that is a path on its own site, so a
	// course launch lands in the course.
	if numeric.MatchString(s.Course) {
		subject.RelayState = "/courses/" + s.Course
	}
	return subject, nil
}

// RegisterSAML saves UnlockEd's identity provider as a SAML authentication
// provider in the Canvas account, matching students by NameID, and returns
// it with Canvas's own SAML settings. An earlier SAML registration is updated
// in place, as is a SAML provider already naming UnlockEd's identity
// provider (left by a registration that didn't finish); anything else, such
// as the OpenID Connect provider it replaces, is left alone and a new one is
// created.
func (a *Adapter) RegisterSAML(ctx context.Context, r providers.SAMLRegistration) (providers.SAMLRegistered, error) {
	if a.client == nil {
		return providers.SAMLRegistered{}, a.UnimplementedError(providers.OpCheckConfiguration)
	}
	acs, err := acsURL(r.Options[OptionBrowserOrigin])
	if err != nil {
		return providers.SAMLRegistered{}, err
	}
	// Read first, so a Canvas whose metadata can't be read is left
	// unchanged.
	md, err := a.client.spMetadata(ctx)
	if err != nil {
		return providers.SAMLRegistered{}, err
	}
	// Residents' signed sign-ins go to the browser address; one Canvas
	// doesn't list, such as a typo, would send them somewhere else.
	if len(md.acs) > 0 && !slices.Contains(md.acs, acs) {
		return providers.SAMLRegistered{}, fmt.Errorf("Canvas's SAML settings send residents' sign-ins to %s, not %s. Save the resident browser address Canvas uses, then set up resident sign-in again", md.acs[0], acs)
	}
	id, err := a.client.saveSAMLProvider(ctx, r.IdPMetadata, r.ExistingID, r.IdPEntityID)
	if err != nil {
		return providers.SAMLRegistered{}, err
	}
	return providers.SAMLRegistered{ID: id, EntityID: md.entityID, ACSURL: acs, SigningCertificates: md.certs}, nil
}

// BindSAMLLogin points the student's login at the SAML provider, such as a
// login created for the OpenID Connect provider it replaces, and returns the
// login's unique ID.
func (a *Adapter) BindSAMLLogin(ctx context.Context, l providers.SAMLLogin) (string, error) {
	if a.client == nil {
		return "", a.UnimplementedError(providers.OpCreateStudent)
	}
	_, unique, err := a.client.moveLogin(ctx, l.StudentID, l.LoginID, l.Username, l.Options[OptionAuthenticationProviderID])
	return unique, err
}

// BindSAMLLogins moves each student's login to the SAML provider, reading
// the student's logins and changing only the one that points elsewhere; other
// users' logins are never changed. Canvas lists an account's logins only one
// user at a time, so it works through students a few at a time. A login it
// couldn't move, or didn't reach before ctx ended, counts as Left.
func (a *Adapter) BindSAMLLogins(ctx context.Context, logins []providers.SAMLLogin, options providers.ProviderOptions) (providers.SAMLLoginsBound, error) {
	if a.client == nil {
		return providers.SAMLLoginsBound{}, a.UnimplementedError(providers.OpCreateStudent)
	}
	authProvider := options[OptionAuthenticationProviderID]
	if !numeric.MatchString(authProvider) {
		return providers.SAMLLoginsBound{}, errors.New("Set up resident sign-in before moving residents' logins")
	}
	const workers = 4
	var (
		mu     sync.Mutex
		result providers.SAMLLoginsBound
		wg     sync.WaitGroup
	)
	next := make(chan providers.SAMLLogin)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for l := range next {
				moved, _, err := a.client.moveLogin(ctx, l.StudentID, l.LoginID, l.Username, authProvider)
				mu.Lock()
				if err != nil {
					result.Left++
				} else if moved {
					result.Moved++
				}
				mu.Unlock()
			}
		}()
	}
	for i, l := range logins {
		if ctx.Err() != nil {
			mu.Lock()
			result.Left += len(logins) - i
			mu.Unlock()
			break
		}
		next <- l
	}
	close(next)
	wg.Wait()
	return result, nil
}

// acsURL is where Canvas receives sign-ins: /login/saml at the address
// residents' browsers reach it at.
func acsURL(origin string) (string, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") {
		return "", errors.New("Save Canvas's resident browser address before setting up resident sign-in")
	}
	u.Path = "/login/saml"
	return u.String(), nil
}

func (c *Client) samlProviderForm(metadata string) url.Values {
	return url.Values{"auth_type": {"saml"}, "metadata": {metadata}, "login_attribute": {"NameID"}, "sig_alg": {sigAlg}}
}

// saveSAMLProvider updates existing when it's the account's SAML provider
// for idpEntityID, or else any SAML provider for idpEntityID, and otherwise
// creates one. It returns the provider's ID.
func (c *Client) saveSAMLProvider(ctx context.Context, metadata, existing, idpEntityID string) (string, error) {
	base := "/api/v1/accounts/" + c.account + "/authentication_providers"
	type authProvider struct {
		ID     json.Number `json:"id"`
		Type   string      `json:"auth_type"`
		Entity string      `json:"idp_entity_id"`
	}
	target := ""
	if numeric.MatchString(existing) {
		raw, code, err := c.requestJSON(ctx, "GET", base+"/"+existing, nil)
		if err != nil {
			return "", err
		}
		// Only a SAML provider that already names UnlockEd: the saved ID
		// may be another one, such as the institution's staff sign-in.
		var current authProvider
		if code == 200 && json.Unmarshal(raw, &current) == nil && current.ID.String() == existing && current.Type == "saml" && current.Entity == idpEntityID {
			target = existing
		}
	}
	if target == "" && idpEntityID != "" {
		err := c.getPages(ctx, base+"?per_page=100", func(raw []byte) error {
			var list []authProvider
			if json.Unmarshal(raw, &list) != nil {
				return errors.New("Canvas's sign-in providers could not be read")
			}
			for _, p := range list {
				if target == "" && p.Type == "saml" && p.Entity == idpEntityID && numeric.MatchString(p.ID.String()) {
					target = p.ID.String()
				}
			}
			return nil
		})
		if err != nil {
			return "", errors.New("Canvas's sign-in providers could not be read. Check that the access key's user is a root account admin who can manage authentication providers.")
		}
	}
	const refused = "Canvas didn't accept UnlockEd's sign-in settings. Check that the access key's user is a root account admin who can manage authentication providers."
	if target != "" {
		_, code, err := c.requestJSON(ctx, "PUT", base+"/"+target, c.samlProviderForm(metadata))
		if err != nil {
			return "", err
		}
		if code != 200 {
			return "", errors.New(refused)
		}
		return target, nil
	}
	raw, code, err := c.requestJSON(ctx, "POST", base, c.samlProviderForm(metadata))
	if err != nil {
		return "", err
	}
	if code != 200 && code != 201 {
		return "", errors.New(refused)
	}
	var created authProvider
	if json.Unmarshal(raw, &created) != nil || !numeric.MatchString(created.ID.String()) || created.Type != "saml" {
		return "", errors.New("Canvas didn't return the sign-in provider it created")
	}
	return created.ID.String(), nil
}

// canvasSPMetadata is what UnlockEd reads from Canvas's SAML metadata.
type canvasSPMetadata struct {
	entityID string
	// certs are the certificates Canvas signs with, none when the site has
	// no SAML key.
	certs []string
	// acs are the addresses Canvas takes sign-ins at.
	acs []string
}

// spMetadata reads Canvas's SAML metadata (/saml2).
func (c *Client) spMetadata(ctx context.Context) (canvasSPMetadata, error) {
	raw, code, err := c.requestJSON(ctx, "GET", "/saml2", nil)
	if err != nil {
		return canvasSPMetadata{}, err
	}
	var ed saml.EntityDescriptor
	if code != 200 || xml.Unmarshal(raw, &ed) != nil || ed.EntityID == "" || len(ed.SPSSODescriptors) == 0 {
		return canvasSPMetadata{}, errors.New("Canvas's SAML metadata could not be read")
	}
	md := canvasSPMetadata{entityID: ed.EntityID, certs: []string{}}
	seen := map[string]bool{}
	for _, sp := range ed.SPSSODescriptors {
		for _, a := range sp.AssertionConsumerServices {
			if a.Location != "" && !slices.Contains(md.acs, a.Location) {
				md.acs = append(md.acs, a.Location)
			}
		}
		for _, key := range sp.KeyDescriptors {
			if key.Use != "" && key.Use != "signing" {
				continue
			}
			for _, cert := range key.KeyInfo.X509Data.X509Certificates {
				data := strings.Join(strings.Fields(cert.Data), "")
				if data != "" && !seen[data] {
					seen[data] = true
					md.certs = append(md.certs, data)
				}
			}
		}
	}
	return md, nil
}

type login struct {
	ID       json.Number `json:"id"`
	Account  json.Number `json:"account_id"`
	Unique   string      `json:"unique_id"`
	Provider json.Number `json:"authentication_provider_id"`
}

// logins lists user's logins, every page of them.
func (c *Client) logins(ctx context.Context, user string) ([]login, error) {
	var logins []login
	err := c.getPages(ctx, "/api/v1/users/"+user+"/logins?per_page=100", func(raw []byte) error {
		var page []login
		if json.Unmarshal(raw, &page) != nil {
			return errInvalidLogins
		}
		logins = append(logins, page...)
		return nil
	})
	if errors.Is(err, errInvalidLogins) {
		return nil, err
	}
	if err != nil {
		return nil, errors.New("Canvas login could not be verified")
	}
	return logins, nil
}

var errInvalidLogins = errors.New("Invalid Canvas login response")

// moveLogin sets the authentication provider of user's login, found by
// loginID or, without one, by username in the account. It reports whether
// the login was changed, and its unique ID.
func (c *Client) moveLogin(ctx context.Context, user, loginID, username, authProvider string) (bool, string, error) {
	if !numeric.MatchString(user) || !numeric.MatchString(authProvider) || (loginID != "" && !numeric.MatchString(loginID)) {
		return false, "", errors.New("Resident account and configured sign-in provider are required")
	}
	logins, err := c.logins(ctx, user)
	if err != nil {
		return false, "", err
	}
	for _, l := range logins {
		if l.Account.String() != c.account || (loginID != "" && l.ID.String() != loginID) || (loginID == "" && l.Unique != username) {
			continue
		}
		if strings.TrimSpace(l.Unique) == "" {
			return false, "", errors.New("Invalid Canvas login")
		}
		if l.Provider.String() == authProvider {
			return false, l.Unique, nil
		}
		return true, l.Unique, c.putLoginProvider(ctx, l.ID.String(), authProvider)
	}
	return false, "", errors.New("The resident's Canvas login wasn't found; review its account link")
}

// putLoginProvider sets the login's authentication provider and checks the
// login Canvas answers with.
func (c *Client) putLoginProvider(ctx context.Context, loginID, authProvider string) error {
	if !numeric.MatchString(loginID) {
		return errors.New("Invalid Canvas login")
	}
	raw, code, err := c.requestJSON(ctx, "PUT", "/api/v1/accounts/"+c.account+"/logins/"+loginID, url.Values{"login[authentication_provider_id]": {authProvider}})
	if err != nil {
		return err
	}
	var got login
	if code != 200 || json.Unmarshal(raw, &got) != nil || got.ID.String() != loginID || got.Provider.String() != authProvider {
		return errors.New("Canvas didn't move the resident's login to UnlockEd's sign-in")
	}
	return nil
}
