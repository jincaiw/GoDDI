package v2handler

import (
	"encoding/json"
	"net"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/dhcp/optioncodec"
)

// DHCPOption is the v2 DhcpOptions object.
type DHCPOption struct {
	Level    string `json:"level"`
	TargetID string `json:"targetId,omitempty"`
	Code     int    `json:"code"`
	Encoding string `json:"encoding"`
	Value    string `json:"value"`
	ID       string `json:"id"`
	Revision string `json:"revision"`
	Family   int    `json:"family,omitempty"`
}

// DHCPOptionList is the GET /api/v2/dhcp/options response.
type DHCPOptionList struct {
	Items      []DHCPOption `json:"items"`
	NextCursor *string      `json:"nextCursor"`
}

// v2OptionLevel maps the product's priority onto the contract's level enum.
// "client_class" is the product's name for a class decision; the contract
// shortens it to "class".
func v2OptionLevel(priority string) string {
	switch strings.ToLower(strings.TrimSpace(priority)) {
	case "global":
		return "global"
	case "scope":
		return "scope"
	case "reservation":
		return "reservation"
	case "client_class":
		return "class"
	default:
		return "scope"
	}
}

// v2OptionEncoding maps the codec's Kind onto the contract's encoding enum.
// An empty result means the kind has no faithful contract value; such an
// option is left out rather than reported with a made-up encoding.
func v2OptionEncoding(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "text":
		return "string"
	case "ipv4":
		return "ipv4"
	case "ipv4-list":
		return "ipv4_list"
	case "ipv6":
		return "ipv6"
	case "ipv6-list":
		return "ipv6_list"
	case "uint32":
		return "uint32"
	case "uint8":
		return "uint8"
	case "uint16":
		return "uint16"
	case "hex":
		return "hex"
	default:
		// uint16-list and any future kind have no contract enum value.
		return ""
	}
}

// optionFamily infers the option family from a scope's subnet CIDR. A scope
// with an unparseable subnet yields no family, and the option is left out
// rather than assigned one arbitrarily.
func optionFamily(subnet string) optioncodec.Family {
	_, ipnet, err := net.ParseCIDR(strings.TrimSpace(subnet))
	if err != nil {
		return 0
	}
	if ipnet.IP.To4() != nil {
		return optioncodec.Family4
	}
	return optioncodec.Family6
}

// listDHCPOptions is shared by list and detail.
func listDHCPOptions(w http.ResponseWriter, r *http.Request, detailID string) {
	if handler.DNSServices == nil || handler.DNSServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "DHCP services are not initialized")
		return
	}
	db := handler.DNSServices.DB
	page, pageSize := responsePage(r)
	var where string
	var args []any
	if detailID != "" {
		where = " WHERE o.id = ?"
		args = append(args, detailID)
	}
	rows, err := db.Query(`
		SELECT o.id, o.scope_id, COALESCE(o.reservation_id, ''), o.code, o.value,
		       COALESCE(o.priority, 'scope'), s.subnet
		FROM dhcp_options o JOIN dhcp_scopes s ON s.id = o.scope_id`+
		where+` ORDER BY o.code, o.id LIMIT ? OFFSET ?`,
		append(args, pageSize, (page-1)*pageSize)...)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "listing DHCP options failed")
		return
	}
	// Drain and close before follow-up queries: one connection.
	type optRow struct {
		id, scopeID, reservationID, value, priority, subnet string
		code                                                int
	}
	var staged []optRow
	for rows.Next() {
		var o optRow
		if err := rows.Scan(&o.id, &o.scopeID, &o.reservationID, &o.code,
			&o.value, &o.priority, &o.subnet); err != nil {
			rows.Close()
			writeV2Error(w, http.StatusInternalServerError, "reading a DHCP option failed")
			return
		}
		staged = append(staged, o)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		writeV2Error(w, http.StatusInternalServerError, "reading DHCP options failed")
		return
	}
	rows.Close()

	items := make([]DHCPOption, 0, len(staged))
	for _, o := range staged {
		if _, err := uuid.Parse(o.id); err != nil {
			continue
		}
		family := optionFamily(o.subnet)
		if family == 0 {
			continue
		}
		// encoding is required by the contract but has no stored column. The
		// codec's definition for this code and family is the authoritative
		// source; a code the codec does not define has no encoding to report,
		// so it is left out rather than assigned one.
		def, ok := optioncodec.DefinitionFor(family, o.code)
		if !ok {
			continue
		}
		encoding := v2OptionEncoding(def.Kind)
		if encoding == "" {
			continue
		}
		opt := DHCPOption{
			Level: v2OptionLevel(o.priority), Code: o.code, Encoding: encoding,
			Value: o.value, ID: o.id, Revision: "0", Family: int(family),
		}
		switch opt.Level {
		case "scope":
			opt.TargetID = o.scopeID
		case "reservation":
			opt.TargetID = o.reservationID
		}
		items = append(items, opt)
	}

	if detailID != "" {
		if len(items) == 0 {
			writeV2Error(w, http.StatusNotFound, "DHCP option not found")
			return
		}
		writeV2JSON(w, http.StatusOK, items[0])
		return
	}
	var next *string
	if len(items) == pageSize {
		c := strconv.Itoa(page + 1)
		next = &c
	}
	writeV2JSON(w, http.StatusOK, DHCPOptionList{Items: items, NextCursor: next})
}

// ListDHCPOptions handles GET /api/v2/dhcp/options.
func ListDHCPOptions(w http.ResponseWriter, r *http.Request) {
	r = captureDraftDigest(r)
	listDHCPOptions(w, r, "")
}

// GetDHCPOption handles GET /api/v2/dhcp/options/{id}.
func GetDHCPOption(w http.ResponseWriter, r *http.Request) {
	r = captureDraftDigest(r)
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "option id must be a UUID")
		return
	}
	listDHCPOptions(w, r, id)
}

// CreateDHCPOption handles POST /api/v2/dhcp/options.
//
// The option is appended to a draft's change set, not written to the data
// plane. The contract's encoding and level enums are checked here so an option
// the codec cannot represent is refused at write time -- otherwise it would
// be stored and then hidden by the v2 read path.
func CreateDHCPOption(w http.ResponseWriter, r *http.Request) {
	r = captureDraftDigest(r)
	var body struct {
		Level    string `json:"level"`
		TargetID string `json:"targetId"`
		Code     int    `json:"code"`
		Encoding string `json:"encoding"`
		Value    string `json:"value"`
		Family   int    `json:"family"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	switch v2OptionLevel(body.Level) {
	case "global", "scope", "class", "reservation":
		if v2OptionLevel(body.Level) != body.Level {
			writeV2Error(w, http.StatusBadRequest, "level is not a contract value")
			return
		}
	default:
		writeV2Error(w, http.StatusBadRequest, "level is not a contract enum value")
		return
	}
	// Validate against the contract's enum directly. v2OptionEncoding maps
	// codec kinds to that enum and is not an enum membership test.
	switch body.Encoding {
	case "string", "ipv4", "ipv4_list", "uint32", "hex", "ipv6", "ipv6_list",
		"uint8", "uint16", "domain_list", "classless_routes":
	default:
		writeV2Error(w, http.StatusBadRequest, "encoding is not a contract enum value")
		return
	}
	if body.Code < 0 || body.Code > 65535 {
		writeV2Error(w, http.StatusBadRequest, "code is out of range")
		return
	}
	if len(body.Value) > 4096 {
		writeV2Error(w, http.StatusBadRequest, "value is too long")
		return
	}
	if body.Family != 4 && body.Family != 6 {
		writeV2Error(w, http.StatusBadRequest, "family must be 4 or 6")
		return
	}
	obj := map[string]any{
		"id": uuid.New().String(), "level": body.Level,
		"code": body.Code, "encoding": body.Encoding,
		"value": body.Value, "revision": "1", "family": body.Family,
	}
	if body.TargetID != "" {
		tid, err := uuid.Parse(body.TargetID)
		if err != nil {
			writeV2Error(w, http.StatusBadRequest, "targetId must be a UUID")
			return
		}
		obj["targetId"] = tid.String()
	}
	CreateInDraft(w, r, "dhcp_option", func() (map[string]any, error) { return obj, nil })
}
