package ddi

import (
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"

	"github.com/jincaiw/GoDDI/internal/dhcp/reservation"
	"github.com/jincaiw/GoDDI/internal/dns/zone"
	"github.com/jincaiw/GoDDI/internal/ipam/address"
)

type values = map[string]string

func (r *ImportRow) reject(field, issue string) error {
	r.Action = "conflict"
	r.Field = field
	r.Issue = issue
	return nil
}

func (b *batch) stage(kind string, in inputRow) (ImportRow, UndoStep, error) {
	r := ImportRow{Line: in.line, Action: "create"}
	step := UndoStep{Line: in.line}
	v := in.values
	if v == nil {
		r.reject("csv", "width")
		return r, step, nil
	}
	for _, f := range strings.Fields(importFields[kind]) {
		if len(v[f]) > 1024 || strings.ContainsAny(v[f], "\r\n") {
			r.reject(f, "invalid")
			return r, step, nil
		}
	}
	var err error
	switch kind {
	case "records":
		err = b.record(v, &r, &step)
	case "reservations":
		err = b.reservation(v, &r, &step)
	case "assets":
		err = b.asset(v, &r, &step)
	case "addresses":
		err = b.address(v, &r, &step)
	default:
		err = ErrInput
	}
	if err == nil && r.Action == "create" && step.Resource == "" {
		return r, step, ErrInput
	}
	return r, step, err
}

func (b *batch) duplicate(key string) bool {
	if b.seen[key] {
		return true
	}
	b.seen[key] = true
	return false
}
func canonicalMAC(raw string) string {
	mac, err := net.ParseMAC(raw)
	if err != nil || len(mac) != 6 {
		return ""
	}
	return mac.String()
}
func (b *batch) address(v values, r *ImportRow, s *UndoStep) error {
	space, sub := v["space_id"], v["subnet_id"]
	r.Target, r.Label = space+" / "+sub, v["ip_address"]
	var cidr string
	err := b.tx.QueryRowContext(b.ctx, `SELECT n.cidr FROM ipam_subnets n JOIN ipam_spaces s ON s.id=n.space_id WHERE n.id=? AND n.space_id=? AND n.kind='SUBNET' AND n.lifecycle_state='active' AND s.lifecycle_state='active'`, sub, space).Scan(&cidr)
	if errors.Is(err, sql.ErrNoRows) {
		return r.reject("subnet_id", "parent")
	}
	if err != nil {
		return err
	}
	ip, _, _, err := address.ParseIP(v["ip_address"], cidr)
	if err != nil {
		return r.reject("ip_address", "range")
	}
	b.stamps = append(b.stamps, cidr)
	r.Label = ip
	if b.duplicate(space + "/" + ip) {
		return r.reject("ip_address", "duplicate")
	}
	mac := canonicalMAC(v["mac_address"])
	if mac == "" && v["mac_address"] != "" {
		return r.reject("mac_address", "invalid")
	}
	status := address.Status(strings.ToLower(v["status"]))
	if status == "" {
		status = address.StatusUsed
	}
	if status != address.StatusStatic && status != address.StatusUsed && status != address.StatusReserved {
		return r.reject("status", "invalid")
	}
	var id, existingMAC string
	var same bool
	err = b.tx.QueryRowContext(b.ctx, `SELECT id,coalesce(mac_address,''),subnet_id=? AND status=? AND
 coalesce(hostname,'')=? AND coalesce(owner,'')=? AND coalesce(device,'')=? AND coalesce(location,'')=? AND coalesce(description,'')=?
 FROM ipam_addresses WHERE space_id=? AND ip_address=?`, sub, status, v["hostname"], v["owner"], v["device"], v["location"], v["description"], space, ip).Scan(&id, &existingMAC, &same)
	if err == nil {
		b.stamps = append(b.stamps, id)
		if same && (existingMAC == mac || mac != "" && canonicalMAC(existingMAC) == mac) {
			r.Action = "unchanged"
			return nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	s.Parent, s.Undo = sub, "release"
	s.Resource, err = address.NewManager(b.DB).ImportNewTx(b.tx, space, address.AllocateRequest{
		Actor: b.User, Reason: "CSV " + b.id, SubnetID: sub, IPAddress: ip, MACAddress: mac, Status: status, Hostname: v["hostname"], Owner: v["owner"], Device: v["device"], Location: v["location"], Description: v["description"],
	})
	if errors.Is(err, address.ErrAddressTaken) {
		return r.reject("ip_address", "exists")
	}
	return err
}

func (b *batch) bindOwner(commit bool) (func(), error) {
	if b.Live == nil {
		return nil, ErrOwner
	}
	if b.Live == b.DB {
		b.owner = b.tx
		return func() {}, nil
	}
	live, err := b.Live.BeginTx(b.ctx, nil)
	if err != nil {
		return nil, ErrOwner
	}
	release := func() { _ = live.Rollback() }
	if commit {
		// SQLite obtains a write reservation even with a false predicate. No
		// lease is mutated. The control transaction must commit before release.
		if _, err = live.ExecContext(b.ctx, "UPDATE dhcp_leases SET id=id WHERE 0"); err != nil {
			release()
			return nil, ErrOwner
		}
	}
	b.owner = live
	return release, nil
}

const macKeySQL = "lower(replace(replace(replace(mac_address,':',''),'-',''),'.',''))"

func (b *batch) reservation(v values, r *ImportRow, s *UndoStep) error {
	scope, space := v["scope_id"], v["space_id"]
	r.Target, r.Label = space+" / "+scope, v["ip_address"]
	ip, err := netip.ParseAddr(v["ip_address"])
	if err != nil || !ip.Is4() {
		return r.reject("ip_address", "range")
	}
	mac := canonicalMAC(v["mac_address"])
	if mac == "" {
		return r.reject("mac_address", "invalid")
	}
	if b.duplicate("mac/" + mac) {
		return r.reject("mac_address", "duplicate")
	}
	if b.duplicate(scope + "/" + ip.String()) {
		return r.reject("ip_address", "duplicate")
	}
	var network, start, end, matched string
	var matches int
	err = b.tx.QueryRowContext(b.ctx, `SELECT d.subnet,d.start_ip,d.end_ip,count(n.id),coalesce(min(n.space_id),'') FROM dhcp_scopes d
 LEFT JOIN ipam_subnets n ON d.subnet=n.cidr AND n.kind='SUBNET' AND n.lifecycle_state='active'
 AND EXISTS(SELECT 1 FROM ipam_spaces sp WHERE sp.id=n.space_id AND sp.lifecycle_state='active')
 WHERE d.id=? GROUP BY d.id`, scope).Scan(&network, &start, &end, &matches, &matched)
	if errors.Is(err, sql.ErrNoRows) {
		return r.reject("scope_id", "parent")
	}
	if err != nil {
		return err
	}
	if matches != 1 || matched != space || space == "" {
		return r.reject("space_id", "ambiguous")
	}
	prefix, e := netip.ParsePrefix(network)
	a, e1 := netip.ParseAddr(start)
	z, e2 := netip.ParseAddr(end)
	if e != nil || e1 != nil || e2 != nil || !prefix.Contains(ip) || ip.Less(a) || z.Less(ip) {
		return r.reject("ip_address", "range")
	}
	b.stamps = append(b.stamps, network, start, end)
	var id string
	var equal bool
	key := strings.ReplaceAll(mac, ":", "")
	err = b.tx.QueryRowContext(b.ctx, `SELECT id,scope_id=? AND ip_address=? AND `+macKeySQL+`=? AND enabled=1 AND
 coalesce(hostname,'')=? AND coalesce(description,'')=? AND NOT EXISTS(SELECT 1 FROM dhcp_reservation_identity i WHERE i.reservation_id=dhcp_reservations.id AND i.identity_type<>'mac')
 FROM dhcp_reservations WHERE (scope_id=? AND ip_address=?) OR `+macKeySQL+`=? ORDER BY 2 LIMIT 1`,
		scope, ip.String(), key, v["hostname"], v["description"], scope, ip.String(), key).Scan(&id, &equal)
	if err == nil {
		if !equal {
			return r.reject("mac_address", "exists")
		}
		b.stamps = append(b.stamps, id)
		r.Action = "unchanged"
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var blocked bool
	if err = b.tx.QueryRowContext(b.ctx, `SELECT EXISTS(SELECT 1 FROM ipam_addresses WHERE space_id=? AND ip_address=? AND status!='available')
 OR EXISTS(SELECT 1 FROM dhcp_reservation_identity WHERE scope_id=? AND (ip_address=? OR (identity_type='mac' AND lower(client_key)=?)))`, space, ip.String(), scope, ip.String(), key).Scan(&blocked); err != nil {
		return err
	}
	if blocked {
		return r.reject("ip_address", "held")
	}
	if err = b.owner.QueryRowContext(b.ctx, `SELECT
 EXISTS(SELECT 1 FROM dhcp_scopes WHERE id=? AND (subnet<>? OR start_ip<>? OR end_ip<>?))
 OR EXISTS(SELECT 1 FROM dhcp_leases WHERE scope_id=? AND status IN ('active','offered','conflict') AND (julianday(lease_end)>julianday('now') OR julianday(lease_end) IS NULL)
 AND (ip_address=? OR `+macKeySQL+`=?))
 OR EXISTS(SELECT 1 FROM dhcp_reservations WHERE enabled=1 AND (scope_id=? AND ip_address=? OR `+macKeySQL+`=?))
 OR EXISTS(SELECT 1 FROM ipam_fenced_addresses WHERE ip_address=?)
 OR EXISTS(SELECT 1 FROM resource_hold WHERE space_id=? AND family=4 AND lo<=? AND hi>=?)`,
		scope, network, start, end, scope, ip.String(), key, scope, ip.String(), key, ip.String(), space, ip.AsSlice(), ip.AsSlice()).Scan(&blocked); err != nil {
		return fmt.Errorf("%w: %v", ErrOwner, err)
	}
	if blocked {
		return r.reject("ip_address", "held")
	}
	s.Parent, s.Undo = scope, "unreserve"
	s.Resource, err = reservation.CreateReservationTx(b.tx, scope, ip.String(), mac, v["hostname"], reservation.ReservationOptions{Description: v["description"]})
	if errors.Is(err, reservation.ErrDuplicate) {
		return r.reject("mac_address", "exists")
	}
	return err
}

func (b *batch) zone(id string) (*zone.ImportBatch, error) {
	if z, ok := b.dns[id]; ok {
		return z, nil
	}
	if b.DNS == nil {
		return nil, ErrOwner
	}
	z, err := b.DNS.OpenImportTx(b.tx, id, b.User, b.Roles)
	if err != nil {
		return nil, err
	}
	b.dns[id] = z
	return z, nil
}
func (b *batch) mayRead(rec *Receipt) bool {
	for _, s := range rec.Steps {
		if _, err := b.zone(s.Parent); err != nil {
			return false
		}
	}
	return true
}
func (b *batch) record(v values, r *ImportRow, s *UndoStep) error {
	r.Target = v["zone_id"]
	typ := strings.ToUpper(v["type"])
	r.Label = v["name"] + " " + typ
	z, err := b.zone(r.Target)
	if errors.Is(err, zone.ErrImportDenied) {
		return r.reject("zone_id", "parent")
	}
	if err != nil {
		return err
	}
	info := z.Zone()
	b.stamps = append(b.stamps, info.Name, strconv.Itoa(info.DefaultTTL), fmt.Sprint(info.Serial))
	opts := zone.RecordOptions{Name: v["name"], Type: typ, Value: v["value"], Comment: v["comment"]}
	switch typ {
	case "A", "AAAA", "NS", "CNAME", "TXT", "PTR":
	case "MX":
		n, err := strconv.ParseUint(v["priority"], 10, 16)
		if err != nil {
			return r.reject("priority", "invalid")
		}
		priority := int(n)
		opts.Priority = &priority
	default:
		return r.reject("type", "invalid")
	}
	if typ != "MX" && v["priority"] != "" {
		return r.reject("priority", "invalid")
	}
	if v["ttl"] != "" {
		n, err := strconv.ParseUint(v["ttl"], 10, 31)
		if err != nil {
			return r.reject("ttl", "invalid")
		}
		ttl := int(n)
		opts.TTL = &ttl
	}
	if b.duplicate(hashImport([]string{r.Target, strings.ToLower(opts.Name), typ, opts.Value})) {
		return r.reject("name", "duplicate")
	}
	s.Parent, s.Undo = r.Target, "remove_record"
	s.Resource, err = z.Stage(opts)
	if err != nil {
		return r.reject("value", "record")
	}
	if s.Resource == "" {
		r.Action = "unchanged"
	}
	return nil
}
