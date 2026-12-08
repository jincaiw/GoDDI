package v2handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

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

	dumpResponse(t, "getLicenseStatus", rec.Body.Bytes())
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

	dumpResponse(t, "getPresentationSettings", rec.Body.Bytes())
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

// The resolver reports the values in effect, and dnssecValidation is false
// when no zone is signed: claiming true would assert a protection that is not
// engaged.
func TestResolverReportsTheValuesInEffect(t *testing.T) {
	store := newZoneServices(t)
	db := newControlServices(t)
	previous := handler.SystemServices
	handler.SystemServices = &handler.SystemServiceContainer{DB: db, SettingsMgr: system.NewManager(db)}
	t.Cleanup(func() { handler.SystemServices = previous })

	// One unsigned zone: nothing is validated.
	seedZone(t, store, "unsigned.test.", "primary", 300, 1)

	rec := httptest.NewRecorder()
	v2handler.GetResolver(rec, httptest.NewRequest(http.MethodGet, "/api/v2/dns/resolver", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "getDnsResolver", rec.Body.Bytes())
	for _, k := range []string{"enabled", "allowedCidrs", "dnssecValidation",
		"cacheEntries", "serveStale", "revision"} {
		if _, ok := raw[k]; !ok {
			t.Fatalf("resolver is missing %q: %v", k, raw)
		}
	}
	if len(raw) != 6 {
		t.Fatalf("resolver has %d properties, want the 6 declared: %v", len(raw), raw)
	}
	if raw["dnssecValidation"] != false {
		t.Fatalf("dnssecValidation = %v, want false with no signed zone", raw["dnssecValidation"])
	}
	if raw["revision"] != "0" {
		t.Fatalf("revision = %v", raw["revision"])
	}
	// An empty ACL is reported as an empty array, never as a fabricated list.
	cidrs, ok := raw["allowedCidrs"].([]any)
	if !ok || len(cidrs) != 0 {
		t.Fatalf("allowedCidrs = %v, want an empty array", raw["allowedCidrs"])
	}
}

// The cluster node inventory is not served by this build. An empty list would
// say the cluster has no nodes, which is a different statement from "this
// build does not serve an inventory".
func TestClusterNodesReportsNotImplementedRatherThanAnEmptyList(t *testing.T) {
	rec := httptest.NewRecorder()
	v2handler.GetClusterNodes(rec, httptest.NewRequest(http.MethodGet, "/api/v2/cluster/nodes", nil))
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("content type = %q", ct)
	}
	var p map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("a 501 is not a problem document: %v", err)
	}
	if p["status"] != float64(http.StatusNotImplemented) {
		t.Fatalf("problem status = %v", p["status"])
	}
}

// The time-zone catalogue is a fixed asset with a real, locally verifiable
// provenance. This test asserts what the contract needs on the wire: a version
// string, a non-empty list of canonical identifiers, and no host-dependent
// values such as Local or POSIX offsets.
func TestTimeZoneCatalogueContractShape(t *testing.T) {
	rec := httptest.NewRecorder()
	v2handler.GetTimeZoneCatalog(rec, httptest.NewRequest(http.MethodGet,
		"/api/v2/system/time-zones", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var cat struct {
		TZDBVersion string   `json:"tzdbVersion"`
		Zones       []string `json:"zones"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &cat); err != nil {
		t.Fatal(err)
	}
	if cat.TZDBVersion == "" || len(cat.Zones) == 0 {
		t.Fatalf("empty catalogue: %s", rec.Body.String())
	}
	seen := map[string]bool{}
	for _, z := range cat.Zones {
		if seen[z] {
			t.Fatalf("duplicate zone %q", z)
		}
		seen[z] = true
		if _, err := time.LoadLocation(z); err != nil {
			t.Fatalf("zone %q is not loadable: %v", z, err)
		}
	}
	if !seen["UTC"] || !seen["Asia/Shanghai"] {
		t.Fatalf("UTC or the contract default is missing")
	}
	dumpResponse(t, "getTimeZoneCatalog", rec.Body.Bytes())
}
