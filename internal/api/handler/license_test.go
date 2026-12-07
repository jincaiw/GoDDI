package handler

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jincaiw/GoDDI/internal/license"
)

func licenseFixture(t *testing.T, expires time.Time) (pub ed25519.PublicKey, priv ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func signDoc(t *testing.T, priv ed25519.PrivateKey, expires time.Time) []byte {
	t.Helper()
	now := time.Now().UTC()
	body, err := license.Sign(priv, license.Claims{
		LicenseID: "lic-test", Customer: "Example Org", Product: license.Product,
		Edition: "enterprise", IssuedAt: now.AddDate(-1, 0, 0).Format(time.RFC3339),
		ExpiresAt: expires.UTC().Format(time.RFC3339), GraceDays: 0, Nodes: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func withLicenseService(t *testing.T, pub ed25519.PublicKey, file string) {
	t.Helper()
	InitLicenseService(&LicenseService{File: file, PublicKey: pub})
	t.Cleanup(func() { InitLicenseService(nil) })
}

// Installing a renewal must actually replace the expired licence, or an expired
// installation could never recover through the API.
func TestInstallLicenseReplacesAnExpiredOne(t *testing.T) {
	pub, priv := licenseFixture(t, time.Time{})
	dir := t.TempDir()
	file := filepath.Join(dir, "license.json")
	// Start from an expired licence on disk.
	if err := os.WriteFile(file, signDoc(t, priv, time.Now().AddDate(-1, 0, 0)), 0o600); err != nil {
		t.Fatal(err)
	}
	withLicenseService(t, pub, file)

	// Status before: expired, writes refused.
	rec := httptest.NewRecorder()
	GetLicenseStatus(rec, httptest.NewRequest(http.MethodGet, "/api/v1/system/license", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var before map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &before); err != nil {
		t.Fatal(err)
	}
	data := before["data"].(map[string]any)
	if data["status"] != string(license.StatusExpired) || data["allow_writes"] != false {
		t.Fatalf("before install: %+v", data)
	}

	// Install a valid renewal.
	valid := signDoc(t, priv, time.Now().AddDate(1, 0, 0))
	req := httptest.NewRequest(http.MethodPost, "/api/v1/system/license/install", bytes.NewReader(valid))
	rec = httptest.NewRecorder()
	InstallLicense(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("install = %d: %s", rec.Code, rec.Body.String())
	}

	// Status after: valid, writes allowed, restart flagged.
	rec = httptest.NewRecorder()
	GetLicenseStatus(rec, httptest.NewRequest(http.MethodGet, "/api/v1/system/license", nil))
	var after map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &after); err != nil {
		t.Fatal(err)
	}
	data = after["data"].(map[string]any)
	if data["status"] != string(license.StatusValid) || data["allow_writes"] != true {
		t.Fatalf("after install: %+v", data)
	}
	if data["license_id"] != "lic-test" {
		t.Fatalf("after install, license_id = %v", data["license_id"])
	}
}

// A document that does not verify must be refused AND must not touch the
// installed licence: otherwise a bad upload turns a working installation into a
// broken one.
func TestInstallLicenseRefusesAndLeavesTheOldFile(t *testing.T) {
	pub, priv := licenseFixture(t, time.Time{})
	_, otherPriv := licenseFixture(t, time.Time{})
	dir := t.TempDir()
	file := filepath.Join(dir, "license.json")
	good := signDoc(t, priv, time.Now().AddDate(1, 0, 0))
	if err := os.WriteFile(file, good, 0o600); err != nil {
		t.Fatal(err)
	}
	withLicenseService(t, pub, file)

	for _, tc := range []struct {
		name string
		body []byte
	}{
		{"foreign signature", signDoc(t, otherPriv, time.Now().AddDate(1, 0, 0))},
		{"not a licence", []byte("hello")},
		{"empty", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			InstallLicense(rec, httptest.NewRequest(http.MethodPost, "/install", bytes.NewReader(tc.body)))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("code = %d, want 400: %s", rec.Code, rec.Body.String())
			}
			onDisk, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(onDisk, good) {
				t.Fatal("a refused install overwrote the installed licence")
			}
		})
	}
}

// With enforcement off there is nothing to install, and saying so is better than
// silently writing a file that will never be read.
func TestInstallLicenseWithoutEnforcementIsRefused(t *testing.T) {
	InitLicenseService(&LicenseService{File: filepath.Join(t.TempDir(), "license.json")})
	t.Cleanup(func() { InitLicenseService(nil) })
	rec := httptest.NewRecorder()
	InstallLicense(rec, httptest.NewRequest(http.MethodPost, "/install", bytes.NewReader([]byte("{}"))))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("code = %d, want 400", rec.Code)
	}
}

// The status endpoint must work with enforcement off, so a deployment that never
// ships licences can still be asked what its licence state is.
func TestLicenseStatusWithoutEnforcement(t *testing.T) {
	InitLicenseService(&LicenseService{File: filepath.Join(t.TempDir(), "license.json")})
	t.Cleanup(func() { InitLicenseService(nil) })
	rec := httptest.NewRecorder()
	GetLicenseStatus(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	data := body["data"].(map[string]any)
	if data["enforcement"] != "disabled" {
		t.Fatalf("enforcement = %v, want disabled", data["enforcement"])
	}
}

var _ = base64.StdEncoding

// A read-only licence directory must produce a message that names the cause. The
// install path writes through an atomic rename, so it needs a writable directory;
// a bare "could not be stored" sends an operator to the wrong place.
func TestInstallLicenseReportsAReadOnlyDirectory(t *testing.T) {
	pub, priv := licenseFixture(t, time.Time{})
	dir := t.TempDir()
	file := filepath.Join(dir, "license.json")
	if err := os.WriteFile(file, signDoc(t, priv, time.Now().AddDate(1, 0, 0)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	withLicenseService(t, pub, file)

	rec := httptest.NewRecorder()
	InstallLicense(rec, httptest.NewRequest(http.MethodPost, "/install",
		bytes.NewReader(signDoc(t, priv, time.Now().AddDate(2, 0, 0)))))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("code = %d, want 500", rec.Code)
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("not writable")) {
		t.Fatalf("the message must name the read-only directory, got %s", rec.Body.String())
	}
}

// A bind-mounted licence file cannot be replaced by rename: the mount point is
// the inode, so rename fails with EBUSY. That is the normal deployment shape, so
// the install must fall back to writing through the file rather than returning
// 500. This simulates the mount by making the target a path whose directory
// rename cannot cross -- here, by checking the fallback function directly.
func TestWriteInPlaceReplacesTheContent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "license.json")
	if err := os.WriteFile(path, []byte("old-and-longer-content"), 0o600); err != nil {
		t.Fatal(err)
	}
	want := []byte("new")
	if err := writeInPlace(path, want); err != nil {
		t.Fatalf("writing in place: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// The file must be exactly the new document: a leftover tail from the old
	// one would make the JSON unparseable.
	if !bytes.Equal(got, want) {
		t.Fatalf("content = %q, want %q", got, want)
	}
}

// isBusy has to recognise the message the kernel actually produces, because the
// errno value is platform specific.
func TestIsBusyRecognisesTheMountError(t *testing.T) {
	for _, msg := range []string{
		"rename /a/.tmp /a/b: device or resource busy",
		"rename /a/.tmp /a/b: operation not permitted",
	} {
		if !isBusy(errors.New(msg)) {
			t.Fatalf("message %q was not recognised as a busy mount", msg)
		}
	}
	if isBusy(errors.New("no such file or directory")) {
		t.Fatal("an unrelated error was treated as a busy mount")
	}
	if isBusy(nil) {
		t.Fatal("nil was treated as a busy mount")
	}
}
