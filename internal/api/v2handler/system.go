package v2handler

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2contract"
	"github.com/jincaiw/GoDDI/internal/configver"
	"github.com/jincaiw/GoDDI/internal/tzcat"
)

// Presentation is the v2 presentation settings object.
type Presentation struct {
	Locale   string `json:"locale"`
	TimeZone string `json:"timeZone"`
}

// GetPresentation handles GET /api/v2/system/presentation.
//
// The contract fixes the locale enum and a default time zone. The stored
// server_language is the product's setting; a value outside the contract's
// two locales is not emitted verbatim, because that would make the response
// fail its own schema.
func GetPresentation(w http.ResponseWriter, r *http.Request) {
	if handler.SystemServices == nil || handler.SystemServices.SettingsMgr == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "system settings are not available")
		return
	}
	locale := "zh-CN"
	if raw, err := handler.SystemServices.SettingsMgr.GetSetting("server_language"); err == nil {
		switch strings.TrimSpace(raw) {
		case "en-US", "en", "en_US":
			locale = "en-US"
		case "zh-CN", "zh", "zh_CN":
			locale = "zh-CN"
		}
	}
	// The published display zone is stored in server_timezone. A value that is
	// not a canonical identifier cannot be emitted: the contract's 200 schema
	// admits only canonical names or UTC, and SPEC §230 requires an invalid
	// historical value to be reported rather than silently rewritten. The
	// contract default is reported in that case; it is never guessed from the
	// host, whose tzdb may be a different release.
	timeZone := "Asia/Shanghai"
	if raw, err := handler.SystemServices.SettingsMgr.GetSetting("server_timezone"); err == nil {
		if candidate := strings.TrimSpace(raw); tzcat.Contains(candidate) {
			timeZone = candidate
		}
	}
	writeV2JSON(w, http.StatusOK, Presentation{Locale: locale, TimeZone: timeZone})
}

// LicenseInfo is the part of the licence decision the v2 status reports.
// The router fills it once from the same verifier that gates writes, so the
// status endpoint cannot disagree with enforcement.
type LicenseInfo struct {
	Edition    string
	Status     string
	BoundNodes int
}

var v2LicenseInfo LicenseInfo

// SetLicenseInfo installs the licence view served by /api/v2/license/status.
func SetLicenseInfo(info LicenseInfo) { v2LicenseInfo = info }

// LicenseStatus is the v2 LicenseStatus object.
type LicenseStatus struct {
	Edition    string  `json:"edition"`
	Status     string  `json:"status"`
	ExpiresAt  *string `json:"expiresAt,omitempty"`
	BoundNodes int     `json:"boundNodes"`
}

// v2LicenseEdition maps a stored edition onto the contract enum. A licence
// with an unrecognised edition is reported as professional, the lower of the
// two, rather than claiming enterprise from a value that does not say so.
func v2LicenseEdition(e string) string {
	if strings.EqualFold(strings.TrimSpace(e), "enterprise") {
		return "enterprise"
	}
	return "professional"
}

// v2LicenseStatus maps a license status onto the contract enum.
func v2LicenseStatus(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "active", "valid":
		return "active"
	case "grace":
		return "grace"
	case "expired":
		return "expired"
	default:
		return "invalid"
	}
}

// GetLicenseStatus handles GET /api/v2/license/status.
//
// When licence enforcement is not configured, status is unlicensed internally
// but the contract has no "unlicensed" value: it is reported as invalid, the
// state that actually describes a node with no verifiable licence. Claiming
// "active" for an unlicensed node would hide the missing licence.
func GetLicenseStatus(w http.ResponseWriter, r *http.Request) {
	decision := v2LicenseInfo
	writeV2JSON(w, http.StatusOK, LicenseStatus{
		Edition:    v2LicenseEdition(decision.Edition),
		Status:     v2LicenseStatus(decision.Status),
		BoundNodes: decision.BoundNodes,
	})
}

// TimeZoneCatalog is the GET /api/v2/system/time-zones response. The contract
// forbids additional properties and requires both fields, so it is declared
// explicitly rather than built from a map.
type TimeZoneCatalog struct {
	TZDBVersion string   `json:"tzdbVersion"`
	Zones       []string `json:"zones"`
}

// GetTimeZoneCatalog handles GET /api/v2/system/time-zones.
//
// The catalogue is a fixed asset, not a read of the host's zoneinfo: the
// contract requires the same data the server uses, and SPEC §230 forbids
// relying on the macOS or browser tzdb as the sole authority. The version is
// derived from the Go toolchain's own record of the zip it embeds; both the
// chain and its digests are documented in ADR-0021.
func GetTimeZoneCatalog(w http.ResponseWriter, r *http.Request) {
	writeV2JSON(w, http.StatusOK, TimeZoneCatalog{
		TZDBVersion: tzcat.Version(), Zones: tzcat.Zones(),
	})
}

// presentationInput is the PresentationSettingsPatch body.
type presentationInput struct {
	Locale   string `json:"locale"`
	TimeZone string `json:"timeZone"`
}

// PatchPresentation handles PATCH /api/v2/system/presentation.
//
// The contract marks this operation draft-write and requires X-Draft-Id and
// X-Draft-If-Match, so the change is a draft edit: it must go through validate
// and publish like any other configuration. Writing the settings table directly
// here would let a request that never entered the draft plane change the
// default language and display zone for every operator.
//
// The stored shape is the contract's own two fields, so a publish applies
// exactly what the draft holds.
func PatchPresentation(w http.ResponseWriter, r *http.Request) {
	ref, err := v2contract.ParseDraftRef(r)
	if err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	svc := draftService()
	if svc == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "configuration drafts are not available")
		return
	}
	d, err := svc.Get(ref.ID)
	if err != nil {
		writeV2Error(w, http.StatusNotFound, "draft not found")
		return
	}
	if d.ResourceType != "presentation" {
		writeV2Error(w, http.StatusBadRequest,
			"the draft belongs to a different resource type")
		return
	}
	if ref.Version != d.Version {
		writeV2Error(w, http.StatusPreconditionFailed,
			"the draft changed since it was read; re-read its ETag")
		return
	}
	var body presentationInput
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	if body.Locale == "" && body.TimeZone == "" {
		writeV2Error(w, http.StatusBadRequest, "at least one field is required")
		return
	}
	if body.Locale != "" && body.Locale != "zh-CN" && body.Locale != "en-US" {
		v2contract.WriteProblem(w, (&v2contract.FieldError{
			Type: "about:blank", Status: http.StatusBadRequest, Code: "VALIDATION_FAILED",
			Field: "locale", Detail: "locale must be zh-CN or en-US"}).Problem())
		return
	}
	if body.TimeZone != "" && !tzcat.Contains(body.TimeZone) {
		v2contract.WriteProblem(w, (&v2contract.FieldError{
			Type: "about:blank", Status: http.StatusBadRequest, Code: "VALIDATION_FAILED",
			Field:  "timeZone",
			Detail: "timeZone must be a canonical identifier from the embedded catalogue",
		}).Problem())
		return
	}

	// The patch is applied to the draft's current content, which is the stored
	// pair. An omitted field keeps its value.
	var current configver.PresentationContent
	if err := json.Unmarshal(d.Content, &current); err != nil {
		// A draft that holds no pair yet starts from the contract defaults, so
		// a first edit does not have to restate them.
		current = configver.PresentationContent{Locale: "zh-CN", TimeZone: "Asia/Shanghai"}
	}
	if body.Locale != "" {
		current.Locale = body.Locale
	}
	if body.TimeZone != "" {
		current.TimeZone = body.TimeZone
	}
	merged, err := json.Marshal(current)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "encoding the draft failed")
		return
	}
	updated, err := svc.Update(ref.ID, ref.Version, merged, "v2-client")
	if err != nil {
		writeV2Error(w, http.StatusPreconditionFailed,
			"the draft changed since it was read; re-read its ETag")
		return
	}
	w.Header().Set("X-Draft-ETag", updated.ETag())
	writeV2JSON(w, http.StatusOK, current)
}
