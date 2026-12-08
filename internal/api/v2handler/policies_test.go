package v2handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/v2handler"
)

// apply_lists is a compound product decision with no contract enum value, so
// it is left out rather than guessed to be refuse or block.
func TestListDNSPoliciesMapsActionsAndExcludesCompound(t *testing.T) {
	db := newControlServices(t)
	for _, tc := range []struct {
		id     string
		action string
		want   bool
	}{
		{uuid.New().String(), "allow", true},
		{uuid.New().String(), "block", true},
		{uuid.New().String(), "apply_lists", false},
	} {
		if _, err := db.Exec(`INSERT INTO dns_client_policies (id, name, source_cidr, action, priority, enabled)
			VALUES (?, ?, '192.0.2.0/24', ?, 1, 1)`, tc.id, "p-"+tc.id[:8], tc.action); err != nil {
			t.Fatal(err)
		}
	}

	rec := httptest.NewRecorder()
	v2handler.ListDNSPolicies(rec, httptest.NewRequest(http.MethodGet, "/api/v2/dns/policies", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Items []v2handler.DNSPolicy `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "getDnsPolicies", rec.Body.Bytes())
	if len(body.Items) != 2 {
		t.Fatalf("items = %d, want only allow and block", len(body.Items))
	}
	actions := map[string]bool{}
	for _, it := range body.Items {
		actions[it.Action] = true
		if it.Revision != "0" || it.Pattern != "192.0.2.0/24" || !it.Enabled {
			t.Fatalf("policy = %+v", it)
		}
	}
	if !actions["allow"] || !actions["block"] {
		t.Fatalf("actions = %v", actions)
	}
}
