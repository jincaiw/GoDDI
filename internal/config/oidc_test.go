package config

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestSSOPolicyRequiresExplicitBoundedIdentities(t *testing.T) {
	user, role := uuid.NewString(), uuid.NewString()
	policy := SSOConfig{Enabled: true, Provider: "oidc", Authority: "https://issuer.test/team", RedirectURL: "https://ui.test" + OIDCCallback, ClientID: "console", ClientSecret: uuid.NewString(), Subjects: map[string]string{"subject-private": user}, GroupMapping: `{"net-private":["` + role + `"]}`}
	if m, err := policy.RoleMappings(); err != nil || len(m["net-private"]) != 1 || m["net-private"][0] != role {
		t.Fatal(err)
	}
	for _, mutate := range []func(*SSOConfig){
		func(p *SSOConfig) { p.Authority = "http://issuer.test" },
		func(p *SSOConfig) { p.Authority = "https://name@issuer.test/" },
		func(p *SSOConfig) { p.DiscoveryURL = "https://other.test" },
		func(p *SSOConfig) { p.RedirectURL += "?return=elsewhere" },
		func(p *SSOConfig) { p.RedirectURL = "https://ui.test/wrong" },
		func(p *SSOConfig) { p.AutoRegister = true },
		func(p *SSOConfig) { p.Subjects = map[string]string{"a": user, "b": user} },
		func(p *SSOConfig) { p.Subjects = map[string]string{"": "admin"} },
		func(p *SSOConfig) { p.GroupMapping = `{"team":["editor"]}` },
		func(p *SSOConfig) { p.GroupMapping = `{"team":["` + role + `"],"team":["` + role + `"]}` },
		func(p *SSOConfig) { p.GroupMapping += " {}" },
		func(p *SSOConfig) { p.ClientSecret = "" },
	} {
		invalid := policy
		mutate(&invalid)
		if _, err := invalid.RoleMappings(); err == nil {
			t.Error("accepted invalid mapping or provider")
		}
	}
	cfg := Config{SSO: policy}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{cfg.String(), string(raw)} {
		for _, secret := range []string{policy.ClientSecret, "subject-private", "net-private", user, role} {
			if strings.Contains(s, secret) {
				t.Fatal("identity policy leaked into diagnostics")
			}
		}
	}
	if _, err := (SSOConfig{}).RoleMappings(); err != nil {
		t.Fatal(err)
	}
}
