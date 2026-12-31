package v2handler_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2handler"
	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/configdraft"
	"github.com/jincaiw/GoDDI/internal/dns/dnssecvalidate"
	dnsserver "github.com/jincaiw/GoDDI/internal/dns/server"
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

// Missing runtime evidence must never imply active DNSSEC validation.
func TestResolverReportsTheValuesInEffect(t *testing.T) {
	store := newZoneServices(t)
	db := newControlServices(t)
	previous := handler.SystemServices
	handler.SystemServices = &handler.SystemServiceContainer{DB: db, SettingsMgr: system.NewManager(db)}
	t.Cleanup(func() { handler.SystemServices = previous })

	// A zone with no local runtime evidence.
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
		t.Fatalf("dnssecValidation = %v, want false with no runtime evidence", raw["dnssecValidation"])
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

// Without a control database the inventory cannot be read, and answering with an
// empty list would claim a deployment fact the process cannot know.
func TestClusterNodesWithoutAControlDBIsUnavailable(t *testing.T) {
	previous := handler.SystemServices
	handler.SystemServices = nil
	t.Cleanup(func() { handler.SystemServices = previous })

	rec := httptest.NewRecorder()
	v2handler.GetClusterNodes(rec, httptest.NewRequest(http.MethodGet, "/api/v2/cluster/nodes", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("content type = %q", ct)
	}
	var p map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("a 503 is not a problem document: %v", err)
	}
	if p["code"] != "AUTHORITY_UNAVAILABLE" {
		t.Fatalf("problem code = %v", p["code"])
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

// patchPresentationSettings is draft-write: a request with no draft is refused,
// a stale CAS is 412, and a good edit changes the draft only -- the active
// setting must not move until a publish applies it.
func TestPatchPresentationEditsTheDraftOnly(t *testing.T) {
	db := newControlServices(t)
	settings := system.NewManager(db)
	prev := handler.SystemServices
	handler.SystemServices = &handler.SystemServiceContainer{DB: db, SettingsMgr: settings}
	ds := configdraft.New(db)
	v2handler.SetDraftService(ds)
	t.Cleanup(func() {
		handler.SystemServices = prev
		v2handler.SetDraftService(nil)
	})

	d, err := ds.Create("presentation", "global", 0,
		json.RawMessage(`{"locale":"zh-CN","timeZone":"Asia/Shanghai"}`), "alice")
	if err != nil {
		t.Fatal(err)
	}
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/system/presentation": v2handler.PatchPresentation,
	})
	patch := func(etag, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPatch, "/api/v2/system/presentation",
			bytes.NewBufferString(body))
		r.Header.Set("X-Draft-Id", d.ID)
		if etag != "" {
			r.Header.Set("X-Draft-If-Match", etag)
		}
		r.Header.Set("Idempotency-Key", "idem-key-presentation-001")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}

	// 428 without a CAS.
	if rec := patch("", `{"locale":"en-US"}`); rec.Code != http.StatusPreconditionRequired {
		t.Fatalf("missing CAS: status = %d, body = %s", rec.Code, rec.Body.String())
	}
	// 412 on a stale CAS.
	if rec := patch(`"d:`+d.ID+`:99"`, `{"locale":"en-US"}`); rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("stale CAS: status = %d, body = %s", rec.Code, rec.Body.String())
	}
	// A non-canonical zone is refused at write.
	if rec := patch(d.ETag(), `{"timeZone":"CST"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad zone: status = %d, body = %s", rec.Code, rec.Body.String())
	}

	rec := patch(d.ETag(), `{"locale":"en-US","timeZone":"UTC"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("good patch: status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var view v2handler.Presentation
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.Locale != "en-US" || view.TimeZone != "UTC" {
		t.Fatalf("patched view = %+v", view)
	}
	// The active setting is unchanged: only a publish may move it.
	if got, _ := settings.GetSetting("server_language"); got != "zh-CN" {
		t.Fatalf("a draft edit changed the active language to %q", got)
	}
	updated, _ := ds.Get(d.ID)
	var stored map[string]any
	_ = json.Unmarshal(updated.Content, &stored)
	if stored["locale"] != "en-US" || stored["timeZone"] != "UTC" {
		t.Fatalf("the draft was not edited: %v", stored)
	}
}

// The active view must report a published zone, not a hardcoded default.
// Without this, an operator could publish a display zone and the API would
// keep answering Asia/Shanghai -- the setting would be stored but invisible.
func TestGetPresentationReportsThePublishedTimeZone(t *testing.T) {
	db := newControlServices(t)
	settings := system.NewManager(db)
	if err := settings.EnsureDefaults(nil); err != nil {
		t.Fatal(err)
	}
	prev := handler.SystemServices
	handler.SystemServices = &handler.SystemServiceContainer{DB: db, SettingsMgr: settings}
	t.Cleanup(func() { handler.SystemServices = prev })

	get := func() v2handler.Presentation {
		rec := httptest.NewRecorder()
		v2handler.GetPresentation(rec, httptest.NewRequest(http.MethodGet,
			"/api/v2/system/presentation", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var view v2handler.Presentation
		if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
			t.Fatal(err)
		}
		return view
	}
	if got := get(); got.TimeZone != "Asia/Shanghai" {
		t.Fatalf("fresh install = %+v, want the contract default", got)
	}
	if err := settings.SetSetting("server_timezone", "UTC", "display zone"); err != nil {
		t.Fatal(err)
	}
	if got := get(); got.TimeZone != "UTC" {
		t.Fatalf("published zone was not reported: %+v", got)
	}
	// A non-canonical stored value cannot enter the 200 response; the contract
	// default is reported instead of echoing a value the schema would reject.
	if err := settings.SetSetting("server_timezone", "CST", "display zone"); err != nil {
		t.Fatal(err)
	}
	if got := get(); got.TimeZone != "Asia/Shanghai" {
		t.Fatalf("an invalid stored zone was emitted: %+v", got)
	}
}

func TestResolverRuntimeIndependentOfZoneSigning(t *testing.T) {
	store := newZoneServices(t)
	id := seedZone(t, store, "test.", "primary", 300, 1)
	cfg := &config.Config{}
	cfg.DNS.Recursion.Enabled = true
	srv := dnsserver.New(cfg, nil, nil, nil, nil, nil, nil)
	handler.DNSServices.DNSServer = srv
	if err := srv.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Shutdown(t.Context()) }()
	check := func(want bool, state string) {
		t.Helper()
		rec := httptest.NewRecorder()
		v2handler.GetResolver(rec, httptest.NewRequest(http.MethodGet, "/api/v2/dns/resolver", nil))
		var got struct {
			Validation bool `json:"dnssecValidation"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Validation != want || rec.Header().Get("X-GoDDI-Resolver-State") != state || rec.Header().Get("X-GoDDI-Observed-At") == "" {
			t.Fatalf("state=%v body=%s err=%v", rec.Header(), rec.Body.String(), err)
		}
	}
	for _, signed := range []bool{false, true} {
		if _, err := store.DB.Exec("UPDATE dns_zones SET dnssec_enabled=? WHERE id=?", signed, id); err != nil {
			t.Fatal(err)
		}
		srv.SetTrustAnchors(nil)
		check(false, "running")
		srv.SetTrustAnchors([]dnssecvalidate.TrustAnchor{{Zone: "test."}})
		check(true, "running")
	}
	srv.SetRecursionEnabled(false)
	check(false, "running")
	if err := srv.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	check(false, "stopped")
}
