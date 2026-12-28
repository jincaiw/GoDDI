package config

import (
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"strings"

	"github.com/google/uuid"
)

const OIDCCallback = "/api/v1/auth/oidc/callback"

// RoleMappings validates deployment policy without contacting the identity
// provider. Existing user and role UUIDs pin every grant across renames.
func (c SSOConfig) RoleMappings() (map[string][]string, error) {
	if !c.Enabled {
		return nil, nil
	}
	issuer, err := url.Parse(c.Authority)
	if err != nil || !secureOrigin(issuer) || strings.TrimSpace(c.ClientID) == "" || strings.TrimSpace(c.ClientSecret) == "" || c.Provider != "oidc" || c.AutoRegister {
		return nil, errors.New("sso requires an HTTPS OIDC issuer, client credentials and auto_register=false")
	}
	if c.DiscoveryURL != "" && c.DiscoveryURL != strings.TrimSuffix(c.Authority, "/")+"/.well-known/openid-configuration" {
		return nil, errors.New("sso.discovery_url must match the configured issuer")
	}
	callback, err := url.Parse(c.RedirectURL)
	if err != nil || !secureOrigin(callback) || callback.EscapedPath() != OIDCCallback {
		return nil, errors.New("sso.redirect_url requires HTTPS and the exact GoDDI OIDC callback path")
	}
	bad := errors.New("sso requires explicit subjects and a JSON group_mapping object with unique names and local UUIDs")
	if len(c.Subjects) == 0 || len(c.Subjects) > 10000 || len(c.GroupMapping) > 1<<20 {
		return nil, bad
	}
	ids := map[string]bool{}
	for sub, id := range c.Subjects {
		if strings.TrimSpace(sub) == "" || len(sub) > 255 || !canonicalUUID(id) || ids[id] {
			return nil, bad
		}
		ids[id] = true
	}
	d := json.NewDecoder(strings.NewReader(c.GroupMapping))
	if tk, err := d.Token(); err != nil || tk != json.Delim('{') {
		return nil, bad
	}
	mapping := map[string][]string{}
	for d.More() {
		k, err := d.Token()
		key, ok := k.(string)
		if err != nil || !ok || strings.TrimSpace(key) == "" || len(key) > 256 || mapping[key] != nil {
			return nil, bad
		}
		var roles []string
		if d.Decode(&roles) != nil || len(roles) == 0 {
			return nil, bad
		}
		for _, id := range roles {
			if !canonicalUUID(id) {
				return nil, bad
			}
		}
		mapping[key] = roles
	}
	if _, err := d.Token(); err != nil || len(mapping) == 0 || d.Decode(new(any)) != io.EOF {
		return nil, bad
	}
	return mapping, nil
}

func canonicalUUID(id string) bool {
	v, err := uuid.Parse(id)
	return err == nil && v != uuid.Nil && v.String() == id
}
func secureOrigin(u *url.URL) bool {
	return u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && !u.ForceQuery && u.Fragment == ""
}
