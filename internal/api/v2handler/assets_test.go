package v2handler_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2handler"
)

func assetEnv(t *testing.T) func() {
	t.Helper()
	db := newControlServices(t)
	prev := handler.IPAMServices
	handler.IPAMServices = &handler.IPAMServiceContainer{DB: db}
	return func() { handler.IPAMServices = prev }
}

func TestCreateIPAMAssetAndRefuseBadMAC(t *testing.T) {
	defer assetEnv(t)()
	site := uuid.New().String()
	post := func(mac string) (int, []byte) {
		body, _ := json.Marshal(map[string]any{
			"name": "asset-" + mac, "mac": mac, "siteId": site,
		})
		r := httptest.NewRequest(http.MethodPost, "/api/v2/ipam/assets", bytes.NewReader(body))
		r.Header.Set("Idempotency-Key", "idem-key-asset-"+
			string([]byte{byte('a' + len(mac)%20)})+"-001")
		rec := httptest.NewRecorder()
		v2handler.CreateIPAMAsset(rec, r)
		return rec.Code, rec.Body.Bytes()
	}
	if status, body := post("not-a-mac"); status != http.StatusBadRequest {
		t.Fatalf("bad MAC: status = %d, want 400; body = %s", status, body)
	}
	status, body := post("aa:bb:cc:00:11:22")
	if status != http.StatusCreated {
		t.Fatalf("valid MAC: status = %d, body = %s", status, body)
	}
	var a v2handler.IpamAsset
	if err := json.Unmarshal(body, &a); err != nil {
		t.Fatal(err)
	}
	if a.MAC != "aa:bb:cc:00:11:22" || a.SiteID != site || a.ID == "" || a.Revision != "1" {
		t.Fatalf("asset = %+v", a)
	}
}

func TestCreateIPAMAssetWithoutOptionalFields(t *testing.T) {
	defer assetEnv(t)()
	body, _ := json.Marshal(map[string]any{"name": "bare"})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/ipam/assets", bytes.NewReader(body))
	r.Header.Set("Idempotency-Key", "idem-key-asset-bare-001")
	rec := httptest.NewRecorder()
	v2handler.CreateIPAMAsset(rec, r)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var a v2handler.IpamAsset
	_ = json.Unmarshal(rec.Body.Bytes(), &a)
	if a.MAC != "" || a.SiteID != "" || a.Description != "" {
		t.Fatalf("absent optional fields were filled in: %+v", a)
	}
}

// patchIpamAssetsId and deleteIpamAssetsId are non-draft mutations carrying a
// resource If-Match. A missing header is 428 and a stale one 412; a matching
// one applies. Without this the endpoints silently overwrote each other.
func TestIPAMAssetMutationsRequireResourceCAS(t *testing.T) {
	db := newControlServices(t)
	prev := handler.IPAMServices
	handler.IPAMServices = &handler.IPAMServiceContainer{DB: db}
	t.Cleanup(func() { handler.IPAMServices = prev })

	body, _ := json.Marshal(map[string]any{"name": "cas-asset"})
	cr := httptest.NewRequest(http.MethodPost, "/api/v2/ipam/assets", bytes.NewReader(body))
	cr.Header.Set("Idempotency-Key", "idem-key-asset-cas-001")
	crec := httptest.NewRecorder()
	v2handler.CreateIPAMAsset(crec, cr)
	if crec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body = %s", crec.Code, crec.Body.String())
	}
	var a v2handler.IpamAsset
	if err := json.Unmarshal(crec.Body.Bytes(), &a); err != nil {
		t.Fatal(err)
	}

	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/ipam/assets/{id}": v2handler.PatchIPAMAsset,
	})
	do := func(ifMatch string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPatch, "/api/v2/ipam/assets/"+a.ID,
			bytes.NewBufferString(`{"description":"x"}`))
		if ifMatch != "" {
			r.Header.Set("If-Match", ifMatch)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}
	if rec := do(""); rec.Code != http.StatusPreconditionRequired {
		t.Fatalf("missing If-Match: status = %d, want 428; body = %s", rec.Code, rec.Body.String())
	}
	if rec := do(`"r:999"`); rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("stale If-Match: status = %d, want 412; body = %s", rec.Code, rec.Body.String())
	}
	if rec := do(`"r:` + a.Revision + `"`); rec.Code != http.StatusOK {
		t.Fatalf("matching If-Match: status = %d, body = %s", rec.Code, rec.Body.String())
	}
}
