package ddi

import (
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jincaiw/GoDDI/internal/ipam/address"
)

func (b *batch) asset(v values, r *ImportRow, s *UndoStep) error {
	site, space, sub := v["site_id"], v["space_id"], v["subnet_id"]
	r.Target = site + " / " + space
	r.Label = v["name"] + " · " + v["ip_address"]
	for _, f := range []string{"site_id", "space_id", "subnet_id", "name", "source"} {
		if v[f] == "" || len(v[f]) > 128 {
			return r.reject(f, "invalid")
		}
	}
	at, err := time.Parse(time.RFC3339Nano, v["observed_at"])
	if err != nil || at.After(time.Now()) || at.UnixMilli() <= 0 {
		return r.reject("observed_at", "invalid")
	}
	mac := canonicalMAC(v["mac_address"])
	if mac == "" {
		return r.reject("mac_address", "invalid")
	}
	var cidr string
	err = b.tx.QueryRowContext(b.ctx, `SELECT n.cidr FROM ipam_subnets n
 JOIN ipam_spaces sp ON n.space_id=sp.id JOIN ipam_sites t ON t.id=?
 WHERE n.id=? AND n.space_id=? AND n.kind='SUBNET' AND n.lifecycle_state='active' AND sp.lifecycle_state='active'
 AND (sp.site_id=t.id OR EXISTS(SELECT 1 FROM ipam_space_sites ss WHERE ss.site_id=t.id AND ss.space_id=sp.id))`, site, sub, space).Scan(&cidr)
	if errors.Is(err, sql.ErrNoRows) {
		return r.reject("site_id", "parent")
	}
	if err != nil {
		return err
	}
	ip, _, _, err := address.ParseIP(v["ip_address"], cidr)
	if err != nil {
		return r.reject("ip_address", "range")
	}
	if b.duplicate(hashImport([]any{site, space, ip, v["source"], at.UnixMilli(), v["name"], mac})) {
		r.Action = "unchanged"
		return nil
	}
	var id string
	err = b.tx.QueryRowContext(b.ctx, `SELECT id FROM ipam_inventory_observations WHERE space_id=? AND ip_address=? AND site_id=? AND source=? AND observed_at=? AND name=? AND mac=?`, space, ip, site, v["source"], at.UnixMilli(), v["name"], mac).Scan(&id)
	if err == nil {
		b.stamps = append(b.stamps, id)
		r.Action = "unchanged"
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// Attach new evidence to an existing object without rewriting its name,
	// location or identity. A disagreement remains visible in reconciliation.
	var asset, originalName, originalMAC, originalSite string
	err = b.tx.QueryRowContext(b.ctx, `SELECT id,name,coalesce(mac,''),coalesce(site_id,'') FROM ipam_assets
 WHERE name=? COLLATE NOCASE OR (site_id=? AND lower(mac)=?) ORDER BY name=? COLLATE NOCASE DESC,id LIMIT 1`, v["name"], site, mac, v["name"]).Scan(&asset, &originalName, &originalMAC, &originalSite)
	s.Undo = "remove_evidence"
	if errors.Is(err, sql.ErrNoRows) {
		asset = uuid.NewString()
		_, err = b.tx.ExecContext(b.ctx, "INSERT INTO ipam_assets(id,name,mac,site_id) VALUES(?,?,?,?)", asset, v["name"], mac, site)
		s.Undo = "remove_asset"
	} else if err == nil && originalSite != "" && originalSite != site {
		return r.reject("site_id", "exists")
	}
	if err != nil {
		return err
	}
	b.stamps = append(b.stamps, strings.Join([]string{cidr, originalName, originalMAC, originalSite, s.Undo}, "\x00"))
	s.Parent = asset
	s.Resource = uuid.NewString()
	_, err = b.tx.ExecContext(b.ctx, `INSERT INTO ipam_inventory_observations(id,site_id,space_id,subnet_id,ip_address,asset_id,name,mac,source,observed_at,actor,batch_id)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, s.Resource, site, space, sub, ip, asset, v["name"], mac, v["source"], at.UnixMilli(), b.User, b.id)
	return err
}
