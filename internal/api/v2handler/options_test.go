package v2handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/v2handler"
)

// encoding has no stored column; the codec's definition for the code and
// family is the authoritative source. A code the codec does not define has no
// encoding to report, so it is left out rather than assigned one.
func TestListDHCPOptionsDerivesEncodingFromTheCodec(t *testing.T) {
	db := newIPAMDB(t)
	setDNSServicesDB(t, db)

	scopeID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip)
		VALUES (?, 'v4', '192.0.2.0/24', '192.0.2.10', '192.0.2.20')`, scopeID); err != nil {
		t.Fatal(err)
	}
	// code 3 is ipv4-list in the codec; code 12 is text.
	for _, tc := range []struct {
		id    string
		code  int
		level string
		want  string
	}{
		{uuid.New().String(), 3, "scope", "ipv4_list"},
		{uuid.New().String(), 12, "client_class", "string"},
	} {
		if _, err := db.Exec(`INSERT INTO dhcp_options (id, scope_id, code, value, priority)
			VALUES (?, ?, ?, 'v', ?)`, tc.id, scopeID, tc.code, tc.level); err != nil {
			t.Fatal(err)
		}
	}
	// An undefined code cannot be represented; it must not appear.
	if _, err := db.Exec(`INSERT INTO dhcp_options (id, scope_id, code, value, priority)
		VALUES (?, ?, 65000, 'v', 'scope')`, uuid.New().String(), scopeID); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	v2handler.ListDHCPOptions(rec, httptest.NewRequest(http.MethodGet, "/api/v2/dhcp/options", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Items []v2handler.DHCPOption `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "getDhcpOptions", rec.Body.Bytes())
	if len(body.Items) != 2 {
		t.Fatalf("items = %d, want only the two defined codes", len(body.Items))
	}
	enc := map[string]string{}
	levels := map[string]string{}
	for _, it := range body.Items {
		enc[it.Encoding] = it.Value
		levels[it.Level] = it.Encoding
		if it.Family != 4 || it.Revision != "0" {
			t.Fatalf("option = %+v", it)
		}
	}
	if enc["ipv4_list"] == "" || enc["string"] == "" {
		t.Fatalf("encodings = %v", enc)
	}
	if levels["class"] != "string" {
		t.Fatalf("client_class did not map to level class: %v", levels)
	}
}

func TestDHCPOptionDetailRefusals(t *testing.T) {
	db := newIPAMDB(t)
	setDNSServicesDB(t, db)
	_ = db

	rec := httptest.NewRecorder()
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/dhcp/options/{id}": v2handler.GetDHCPOption,
	})
	h.ServeHTTP(rec, chiReq("/api/v2/dhcp/options/not-a-uuid"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("non-UUID id status = %d", rec.Code)
	}
}
