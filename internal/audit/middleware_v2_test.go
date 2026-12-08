package audit

import "testing"

// A v2 mutation must name the resource it changed. Before this, every v2 audit
// row carried an empty resource type and id, so the trail could not answer
// "what was changed".
func TestParseResourceFromPathHandlesV2(t *testing.T) {
	cases := []struct {
		path     string
		wantType string
		wantID   string
	}{
		{"/api/v2/dns/zones", "zone", ""},
		{"/api/v2/dns/zones/abc-123", "zone", "abc-123"},
		{"/api/v2/dns/records/rec-1", "record", "rec-1"},
		{"/api/v2/dhcp/scopes/sc-1", "scope", "sc-1"},
		{"/api/v2/ipam/subnets/sn-1", "subnet", "sn-1"},
		{"/api/v2/security/users/u-1", "user", "u-1"},
		{"/api/v2/security/roles", "role", ""},
		{"/api/v2/system/backups", "backup", ""},
		// An action word is not an id.
		{"/api/v2/config/drafts/d-1/publish", "draft", "d-1"},
		{"/api/v2/config/validate", "config", ""},
		{"/api/v2/dns/cache/flush", "dns", ""},
		{"/api/v2/dns/diagnose", "dns", ""},
		// v1 keeps its existing interpretation.
		{"/api/v1/users/u-1", "user", "u-1"},
		// v1 keeps its existing interpretation: a nested v1 route names the
		// namespace and leaves the id empty until the third segment.
		{"/api/v1/dns/zones", "dns", ""},
	}
	for _, tc := range cases {
		gotType, gotID := parseResourceFromPath(tc.path)
		if gotType != tc.wantType || gotID != tc.wantID {
			t.Errorf("%s: got (%q,%q), want (%q,%q)",
				tc.path, gotType, gotID, tc.wantType, tc.wantID)
		}
	}
}
