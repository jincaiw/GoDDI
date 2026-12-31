package v2handler

import (
	"bytes"
	"encoding/json"
	"net/http"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/configdraft"
)

func allowResource(w http.ResponseWriter, r *http.Request, kind, id, action string) bool {
	if handler.ConfigResourceAllowed(r, kind, id, action) {
		return true
	}
	writeV2Error(w, http.StatusForbidden, "zone access denied")
	return false
}

func allowDraft(w http.ResponseWriter, r *http.Request, d *configdraft.Draft, action string) bool {
	if !allowResource(w, r, d.ResourceType, d.ResourceID, action) {
		return false
	}
	if !changeZonesAllowed(r, d.ResourceType, d.Content, action) {
		writeV2Error(w, http.StatusForbidden, "zone access denied")
		return false
	}
	return true
}

// Snapshots always belong to their resource ID. A change set may also
// refer to other zones. Check both the original and the merged changes,
// including after an ACL change and before replaying an earlier response.
func changeZonesAllowed(r *http.Request, kind string, raw json.RawMessage, action string) bool {
	if kind != "dns_zone" && kind != "dns_records" {
		return true
	}
	body := bytes.TrimSpace(raw)
	if len(body) == 0 || body[0] != '[' {
		return true
	}
	var changes []struct {
		ID     string `json:"id"`
		ZoneID string `json:"zoneId"`
		Zone   string `json:"zone_id"`
	}
	if err := json.Unmarshal(body, &changes); err != nil {
		return false
	}
	seen := map[string]bool{}
	for _, c := range changes {
		ids := []string{c.ZoneID, c.Zone}
		if kind == "dns_zone" {
			ids = append(ids, c.ID)
		}
		for _, id := range ids {
			if id == "" || seen[id] {
				continue
			}
			if !handler.ConfigResourceAllowed(r, kind, id, action) {
				return false
			}
			seen[id] = true
		}
	}
	return true
}
