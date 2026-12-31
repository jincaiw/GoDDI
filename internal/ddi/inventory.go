package ddi

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/jincaiw/GoDDI/internal/ipam"
	"github.com/jincaiw/GoDDI/internal/ipam/address"
)

const evidenceWindow = 24 * time.Hour
const inventoryPage = 50

type InventoryPage struct {
	Rows        []InventoryItem `json:"rows"`
	Next        string          `json:"next,omitempty"`
	AsOf        int64           `json:"as_of"`
	WindowHours int             `json:"window_hours"`
}
type InventoryItem struct {
	Space     string        `json:"space_id"`
	SpaceName string        `json:"space"`
	Site      string        `json:"site"`
	VLAN      int           `json:"vlan"`
	VLANName  string        `json:"vlan_name"`
	CIDR      string        `json:"cidr"`
	IP        string        `json:"ip_address"`
	Address   string        `json:"address_id,omitempty"`
	Planned   string        `json:"planned"`
	MAC       string        `json:"mac"`
	Name      string        `json:"name"`
	Owner     string        `json:"owner"`
	DHCP      *Observation  `json:"dhcp,omitempty"`
	Sources   []Observation `json:"sources"`
	Truncated bool          `json:"truncated,omitempty"`
	State     string        `json:"state"`
	Evidence  string        `json:"evidence"`
	Review    *Decision     `json:"review,omitempty"`
}
type Observation struct {
	ID        string `json:"id"`
	Source    string `json:"source"`
	At        int64  `json:"at"`
	Name      string `json:"name"`
	MAC       string `json:"mac"`
	Action    string `json:"action,omitempty"`
	Asset     string `json:"asset_id,omitempty"`
	AssetName string `json:"asset_name,omitempty"`
	AssetMAC  string `json:"asset_mac,omitempty"`
	Site      string `json:"site,omitempty"`
	Reference string `json:"reference,omitempty"`
	Recent    bool   `json:"recent"`
}
type Decision struct {
	ID       int64  `json:"id"`
	Evidence string `json:"evidence"`
	Action   string `json:"action"`
	Owner    string `json:"owner"`
	Until    int64  `json:"until_ms"`
	Note     string `json:"note"`
	At       int64  `json:"created_at"`
	Actor    string `json:"actor"`
	Current  bool   `json:"current"`
}
type ReviewInput struct {
	Space    string `json:"space_id"`
	IP       string `json:"ip_address"`
	Evidence string `json:"evidence"`
	Previous int64  `json:"previous"`
	Action   string `json:"action"`
	Owner    string `json:"owner"`
	Until    int64  `json:"until_ms"`
	Note     string `json:"note"`
}

func (o *Observation) fresh(now time.Time) bool {
	return o.At > 0 && o.At <= now.UnixMilli() && o.At > now.Add(-evidenceWindow).UnixMilli()
}

// Decisions never change the facts. The next observation invalidates an old
// confirmation or silence even when it arrived before the deadline.
func (i *InventoryItem) classify(now time.Time) {
	known, identity, conflict := false, false, false
	mac := canonicalMAC(i.MAC)
	match := func(v string) {
		known = true
		v = canonicalMAC(v)
		if v == "" {
			return
		}
		identity = true
		if mac != "" && v != mac {
			conflict = true
		}
		mac = v
	}
	if d := i.DHCP; d != nil {
		d.Recent = d.fresh(now)
		if d.Recent {
			switch d.Action {
			case "bind", "renew", "in_use":
				match(d.MAC)
			case "decline", "contested":
				conflict = true
			}
		}
	}
	for n := range i.Sources {
		o := &i.Sources[n]
		o.Recent = o.fresh(now)
		if !o.Recent {
			continue
		}
		match(o.MAC)
		if o.AssetName == "" || !strings.EqualFold(o.Name, o.AssetName) || o.AssetMAC != "" && canonicalMAC(o.AssetMAC) != canonicalMAC(o.MAC) {
			conflict = true
		}
	}
	switch {
	case conflict:
		i.State = "conflict"
	case !known || i.Truncated:
		i.State = "unknown"
	case i.Planned == "excluded" || i.Planned == "conflict":
		i.State = "conflict"
	case i.Address == "" || i.Planned == "available" || i.Planned == "unknown":
		i.State = "unplanned"
	case identity && i.MAC != "" && canonicalMAC(i.MAC) != "" && mac == canonicalMAC(i.MAC):
		i.State = "consistent"
	default:
		i.State = "observed"
	}
	decision := i.Review
	i.Review = nil
	i.Evidence = ""
	i.Evidence = hashImport(i)
	if decision != nil {
		decision.Current = decision.Evidence == i.Evidence && (decision.Action != "ignore" || decision.Until > now.UnixMilli())
		i.Review = decision
	}
}

// Inventory enumerates only persisted keys, including observations without
// a planned row. Keyset pagination is bounded separately for each source.
func Inventory(ctx context.Context, db *sql.DB, space, after, ip string) (*InventoryPage, error) {
	if space == "" || len(space) > 128 || len(after) > 64 {
		return nil, ErrInput
	}
	if ip != "" {
		var err error
		ip, err = address.NormalizeIP(ip)
		if err != nil {
			return nil, ErrInput
		}
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	return inventoryTx(ctx, tx, space, after, ip, time.Now())
}

const inventorySQL = `WITH planned AS (
 SELECT ip_address AS ip FROM ipam_addresses WHERE space_id=?1 AND ip_address>?2 AND (?3='' OR ip_address=?3)
 ORDER BY ip LIMIT 51
), imported AS (
 SELECT DISTINCT ip_address AS ip FROM ipam_inventory_observations WHERE space_id=?1 AND ip_address>?2 AND (?3='' OR ip_address=?3)
 ORDER BY ip LIMIT 51
), leases AS (
 SELECT DISTINCT json_extract(payload,'$.ip') AS ip FROM dhcp_ipam_observation_events
 WHERE entity='dhcp_lease' AND status='done' AND json_extract(payload,'$.space_id')=?1 AND json_extract(payload,'$.ip')>?2
 AND (?3='' OR json_extract(payload,'$.ip')=?3) AND json_extract(payload,'$.action') IN ('bind','renew','expire','release','decline')
 ORDER BY ip LIMIT 51
), keys AS (
 SELECT ip FROM planned UNION SELECT ip FROM imported UNION SELECT ip FROM leases ORDER BY ip LIMIT 51
)
SELECT k.ip,sp.name,coalesce(t.name,''),coalesce(n.vlan_id,0),coalesce(v.name,''),coalesce(n.cidr,''),
 coalesce(a.id,''),coalesce(a.status,''),coalesce(a.mac_address,''),coalesce(nullif(a.device,''),a.hostname,''),coalesce(a.owner,''),
 coalesce(e.event_id,''),e.occurred_at,e.payload,
 coalesce(o.state,''),o.observed_at,coalesce(o.mac_address,''),coalesce(o.hostname,''),coalesce(o.lease_id,''),
 coalesce(r.id,0),coalesce(r.evidence,''),coalesce(r.action,''),coalesce(r.owner,''),coalesce(r.until_ms,0),coalesce(r.note,''),coalesce(r.created_at,0),coalesce(r.actor,'')
 FROM keys k JOIN ipam_spaces sp ON sp.id=?1 AND sp.lifecycle_state='active'
 LEFT JOIN ipam_sites t ON t.id=sp.site_id
 LEFT JOIN ipam_addresses a ON a.space_id=sp.id AND a.ip_address=k.ip
 LEFT JOIN ipam_subnets n ON n.id=coalesce(a.subnet_id,(SELECT subnet_id FROM ipam_inventory_observations WHERE space_id=?1 AND ip_address=k.ip ORDER BY observed_at DESC,rowid DESC LIMIT 1))
 LEFT JOIN ipam_vlans v ON v.space_id=sp.id AND v.number=n.vlan_id
 LEFT JOIN dhcp_ipam_observation_events e ON e.id=(SELECT id FROM dhcp_ipam_observation_events
   WHERE entity='dhcp_lease' AND status='done' AND json_extract(payload,'$.space_id')=?1 AND json_extract(payload,'$.ip')=k.ip
   AND json_extract(payload,'$.action') IN ('bind','renew','expire','release','decline')
   ORDER BY julianday(occurred_at) DESC,sequence DESC LIMIT 1)
 LEFT JOIN ipam_address_observations o ON o.address_id=a.id AND o.source='dhcp'
 LEFT JOIN ipam_inventory_reviews r ON r.id=(SELECT id FROM ipam_inventory_reviews WHERE space_id=?1 AND ip_address=k.ip ORDER BY id DESC LIMIT 1)
 ORDER BY k.ip`

func inventoryTx(ctx context.Context, tx *sql.Tx, space, after, ip string, now time.Time) (*InventoryPage, error) {
	rows, err := tx.QueryContext(ctx, inventorySQL, space, after, ip)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	p := &InventoryPage{Rows: []InventoryItem{}, AsOf: now.UnixMilli(), WindowHours: int(evidenceWindow.Hours())}
	for rows.Next() {
		if len(p.Rows) == inventoryPage {
			p.Next = p.Rows[inventoryPage-1].IP
			break
		}
		item := InventoryItem{Space: space, Sources: []Observation{}}
		var r Decision
		var ev, projection Observation
		var occurred, seen sql.NullTime
		var raw []byte
		if err = rows.Scan(&item.IP, &item.SpaceName, &item.Site, &item.VLAN, &item.VLANName, &item.CIDR, &item.Address, &item.Planned, &item.MAC, &item.Name, &item.Owner,
			&ev.ID, &occurred, &raw, &projection.Action, &seen, &projection.MAC, &projection.Name, &projection.ID,
			&r.ID, &r.Evidence, &r.Action, &r.Owner, &r.Until, &r.Note, &r.At, &r.Actor); err != nil {
			return nil, err
		}
		if occurred.Valid {
			var fact ipam.LeaseObservationFact
			if err = json.Unmarshal(raw, &fact); err != nil {
				return nil, err
			}
			ev.At, ev.Action, ev.MAC, ev.Name, ev.Reference, ev.Source = occurred.Time.UnixMilli(), fact.Action, fact.MAC, fact.Hostname, fact.LeaseID, "dhcp"
			item.DHCP = &ev
		} else if seen.Valid {
			projection.At, projection.Source = seen.Time.UnixMilli(), "projection"
			item.DHCP = &projection
		}
		if r.ID != 0 {
			item.Review = &r
		}
		p.Rows = append(p.Rows, item)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if err = rows.Close(); err != nil {
		return nil, err
	}
	if len(p.Rows) == 0 {
		return p, nil
	}
	if err = loadObservations(ctx, tx, space, p.Rows); err != nil {
		return nil, err
	}
	for n := range p.Rows {
		p.Rows[n].classify(now)
	}
	return p, nil
}

func loadObservations(ctx context.Context, tx *sql.Tx, space string, items []InventoryItem) error {
	index := map[string]*InventoryItem{}
	var ips []string
	for n := range items {
		index[items[n].IP] = &items[n]
		ips = append(ips, items[n].IP)
	}
	data, err := json.Marshal(ips)
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `WITH sources AS (
 SELECT o.*,dense_rank() OVER (PARTITION BY ip_address,site_id,source ORDER BY observed_at DESC) ranking
 FROM ipam_inventory_observations o WHERE space_id=? AND ip_address IN (SELECT value FROM json_each(?))
 ), latest AS (SELECT *,row_number() OVER(PARTITION BY ip_address ORDER BY observed_at DESC,id) pos FROM sources WHERE ranking=1)
 SELECT o.ip_address,o.id,o.source,o.observed_at,o.name,o.mac,o.asset_id,coalesce(a.name,''),coalesce(a.mac,''),coalesce(s.name,''),o.batch_id
 FROM latest o LEFT JOIN ipam_assets a ON o.asset_id=a.id LEFT JOIN ipam_sites s ON s.id=o.site_id
 WHERE o.pos<=21 ORDER BY o.ip_address,o.pos`, space, string(data))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var ip string
		var o Observation
		if err = rows.Scan(&ip, &o.ID, &o.Source, &o.At, &o.Name, &o.MAC, &o.Asset, &o.AssetName, &o.AssetMAC, &o.Site, &o.Reference); err != nil {
			return err
		}
		item := index[ip]
		if len(item.Sources) == 20 {
			item.Truncated = true
			continue
		}
		item.Sources = append(item.Sources, o)
	}
	return rows.Err()
}

func ReviewInventory(ctx context.Context, db *sql.DB, user string, in ReviewInput) (*Decision, error) {
	ip, err := address.NormalizeIP(in.IP)
	if err != nil || user == "" || in.Space == "" || len(in.Space) > 128 || len(in.Evidence) != 64 {
		return nil, ErrInput
	}
	in.Owner = strings.TrimSpace(in.Owner)
	in.Note = strings.TrimSpace(in.Note)
	if len(in.Owner) > 128 || len(in.Note) > 512 || strings.ContainsAny(in.Owner, "\r\n") {
		return nil, ErrInput
	}
	switch in.Action {
	case "ignore":
		if in.Note == "" || in.Until <= time.Now().UnixMilli() {
			return nil, ErrInput
		}
	case "confirm", "handoff":
		if in.Owner == "" || in.Until != 0 {
			return nil, ErrInput
		}
	default:
		return nil, ErrInput
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, "UPDATE ipam_inventory_reviews SET id=id WHERE 0"); err != nil {
		return nil, err
	}
	now := time.Now()
	page, err := inventoryTx(ctx, tx, in.Space, "", ip, now)
	if err != nil {
		return nil, err
	}
	if len(page.Rows) != 1 {
		return nil, ErrStale
	}
	item := page.Rows[0]
	var prev int64
	if item.Review != nil {
		prev = item.Review.ID
	}
	if item.Evidence != in.Evidence || prev != in.Previous || item.Truncated {
		return nil, ErrStale
	}
	if in.Action == "ignore" {
		if in.Until <= now.UnixMilli() {
			return nil, ErrInput
		}
		in.Owner = item.Owner
		if item.Review != nil && item.Review.Owner != "" {
			in.Owner = item.Review.Owner
		}
	}
	d := &Decision{Evidence: item.Evidence, Action: in.Action, Owner: in.Owner, Until: in.Until, Note: in.Note, At: now.UnixMilli(), Actor: user, Current: true}
	result, err := tx.ExecContext(ctx, `INSERT INTO ipam_inventory_reviews(space_id,ip_address,evidence,action,owner,until_ms,note,created_at,actor) VALUES(?,?,?,?,?,?,?,?,?)`, in.Space, ip, d.Evidence, d.Action, d.Owner, d.Until, d.Note, d.At, d.Actor)
	if err != nil {
		return nil, err
	}
	d.ID, err = result.LastInsertId()
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return d, nil
}
