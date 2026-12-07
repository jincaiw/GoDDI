package api

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/license"
)

// The wiring has one job: turn whatever is on disk into the decision the gate
// uses. Each case here is a state an operator can actually be in.
func TestLicenseDecisionFromDisk(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key := base64.StdEncoding.EncodeToString(pub)
	expired := license.Claims{
		LicenseID: "lic-1", Customer: "Example", Product: license.Product,
		IssuedAt:  time.Now().AddDate(-2, 0, 0).UTC().Format(time.RFC3339),
		ExpiresAt: time.Now().AddDate(-1, 0, 0).UTC().Format(time.RFC3339),
		GraceDays: 0,
	}
	current := expired
	current.LicenseID = "lic-2"
	current.ExpiresAt = time.Now().AddDate(1, 0, 0).UTC().Format(time.RFC3339)

	writeDoc := func(t *testing.T, dir string, c license.Claims) string {
		t.Helper()
		body, err := license.Sign(priv, c)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "license.json")
		if err := os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	for _, tc := range []struct {
		name      string
		document  *license.Claims
		wantWrite bool
	}{
		{"current licence allows writes", &current, true},
		{"expired licence refuses writes", &expired, false},
		{"no licence file allows writes", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfg := &config.Config{}
			cfg.License.PublicKey = key
			cfg.License.File = filepath.Join(dir, "license.json")
			if tc.document != nil {
				writeDoc(t, dir, *tc.document)
			}
			decision := licenseDecision(cfg)
			if decision.AllowWrites != tc.wantWrite {
				t.Fatalf("AllowWrites = %t, want %t (status %s)", decision.AllowWrites, tc.wantWrite, decision.Status)
			}
		})
	}
}

// A licence file that does not verify must block writes and be reported as
// invalid, not as absent: "someone edited this" needs a different response from
// "no licence installed".
func TestTamperedLicenseBlocksWritesAsInvalid(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "license.json")
	if err := os.WriteFile(path, []byte(`{"claims":{"product":"GoDDI"},"signature":"AAAA"}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	cfg.License.PublicKey = base64.StdEncoding.EncodeToString(pub)
	cfg.License.File = path
	decision := licenseDecision(cfg)
	if decision.AllowWrites {
		t.Fatal("a licence that does not verify must block writes")
	}
	if decision.Status != license.StatusInvalid {
		t.Fatalf("status = %s, want invalid", decision.Status)
	}
}
