package v2handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2handler"
	"github.com/jincaiw/GoDDI/internal/system"
)

// A node with no verifiable licence is reported as invalid, not active:
// claiming active would hide the missing licence.
func TestAnUnlicensedNodeIsNotReportedAsActive(t *testing.T) {
	v2handler.SetLicenseInfo(v2handler.LicenseInfo{Status: "unlicensed", BoundNodes: 0})
	t.Cleanup(func() { v2handler.SetLicenseInfo(v2handler.LicenseInfo{}) })

	rec := httptest.NewRecorder()
	v2handler.GetLicenseStatus(rec, httptest.NewRequest(http.MethodGet, "/api/v2/license/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if len(raw) != 3 {
		t.Fatalf("license has %d properties, want the 3 declared: %v", len(raw), raw)
	}
	if raw["status"] != "invalid" {
		t.Fatalf("an unlicensed node has status %v, want invalid", raw["status"])
	}
	if raw["boundNodes"] != float64(0) {
		t.Fatalf("boundNodes = %v, want 0 rather than an invented count", raw["boundNodes"])
	}
	if raw["edition"] != "professional" {
		t.Fatalf("edition = %v, want the lower enum value", raw["edition"])
	}
}

// An enterprise licence keeps its edition, and the enum is not widened for an
// unrecognised stored value.
func TestAnEnterpriseLicenseKeepsItsEdition(t *testing.T) {
	v2handler.SetLicenseInfo(v2handler.LicenseInfo{Edition: "enterprise", Status: "active"})
	t.Cleanup(func() { v2handler.SetLicenseInfo(v2handler.LicenseInfo{}) })
	rec := httptest.NewRecorder()
	v2handler.GetLicenseStatus(rec, httptest.NewRequest(http.MethodGet, "/api/v2/license/status", nil))
	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if raw["edition"] != "enterprise" || raw["status"] != "active" {
		t.Fatalf("license = %v", raw)
	}
}

// An out-of-contract stored locale is mapped into the enum. The host's local
// time zone is not reported as the operator's display zone: the product has no
// persisted zone setting, so the contract's default is used.
func TestPresentationMapsLocaleAndUsesTheContractZone(t *testing.T) {
	db := newControlServices(t)
	previous := handler.SystemServices
	handler.SystemServices = &handler.SystemServiceContainer{DB: db, SettingsMgr: system.NewManager(db)}
	t.Cleanup(func() { handler.SystemServices = previous })

	// An out-of-contract value must not be emitted verbatim.
	if _, err := db.Exec(`INSERT INTO system_settings (key, value) VALUES ('server_language', 'fr-FR')`); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	v2handler.GetPresentation(rec, httptest.NewRequest(http.MethodGet, "/api/v2/system/presentation", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if len(raw) != 2 {
		t.Fatalf("presentation has %d properties, want the 2 declared: %v", len(raw), raw)
	}
	if raw["locale"] != "zh-CN" {
		t.Fatalf("locale = %v, want the contract default for an unknown value", raw["locale"])
	}
	if raw["timeZone"] != "Asia/Shanghai" {
		t.Fatalf("timeZone = %v", raw["timeZone"])
	}
}
