package ipam

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/miekg/dns"
	"strings"
	"time"

	"github.com/jincaiw/GoDDI/internal/ipam/address"
)

// AddressEvent describes an observation, not a guarantee that a lease is still
// valid. Never fill a historical gap from the current contents of a lease row.
type AddressEvent struct {
	At       time.Time `json:"at"`
	Source   string    `json:"source"`
	Action   string    `json:"action"`
	Scope    string    `json:"scope_id"`
	MAC      string    `json:"mac,omitempty"`
	Hostname string    `json:"hostname,omitempty"`
	Lease    string    `json:"lease_id,omitempty"`
}

func (l *Linkage) AddressEvents(ctx context.Context, space, ip string, at time.Time) ([]AddressEvent, error) {
	canonical, err := address.NormalizeIP(ip)
	if err != nil {
		return nil, err
	}
	rows, err := l.db.QueryContext(ctx, `
 SELECT occurred_at,source,payload FROM dhcp_ipam_observation_events
 WHERE status='done' AND entity='dhcp_lease'
 AND json_extract(payload,'$.space_id')=? AND json_extract(payload,'$.ip')=?
 AND julianday(occurred_at)<=julianday(?)
 ORDER BY julianday(occurred_at) DESC,sequence DESC LIMIT 51`, space, canonical, at.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	records := make([]AddressEvent, 0)
	for rows.Next() {
		var p LeaseObservationFact
		var data []byte
		var event AddressEvent
		if err := rows.Scan(&event.At, &event.Source, &data); err != nil {
			return nil, err
		}
		if event.At.After(at) {
			continue
		} // SQLite rounds Julian dates to milliseconds.
		if err := json.Unmarshal(data, &p); err != nil {
			return nil, fmt.Errorf("decode lease observation: %w", err)
		}
		if _, ok := observedStateFor(p.Action); !ok && p.Action != "discover_offer" {
			return nil, fmt.Errorf("unexpected lease observation action")
		}
		event.Scope = p.ScopeID
		event.Action = p.Action
		event.MAC = p.MAC
		event.Hostname = p.Hostname
		event.Lease = p.LeaseID
		records = append(records, event)
	}
	return records, rows.Err()
}

type PlanEvidence struct {
	At        time.Time `json:"at"`
	Action    string    `json:"action"`
	Status    string    `json:"status"`
	ChangedBy string    `json:"changed_by,omitempty"`
	Owner     string    `json:"owner,omitempty"`
	Hostname  string    `json:"hostname,omitempty"`
}

func (l *Linkage) PlanAt(ctx context.Context, space, ip string, at time.Time) (*PlanEvidence, error) {
	var p PlanEvidence
	err := l.db.QueryRowContext(ctx, `
        SELECT created_at,action,COALESCE(new_status,''),COALESCE(changed_by,''),COALESCE(plan_owner,''),COALESCE(plan_hostname,'')
        FROM ipam_history WHERE space_id=? AND ip_address=? AND created_at<=?
        ORDER BY created_at DESC,rowid DESC LIMIT 1`, space, ip, at.UTC().Format(time.DateTime)).Scan(&p.At, &p.Action, &p.Status, &p.ChangedBy, &p.Owner, &p.Hostname)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

type PublicationChange struct {
	At     time.Time `json:"at"`
	ZoneID string    `json:"zone_id"`
	Name   string    `json:"name"`
	Type   string    `json:"type"`
	Value  string    `json:"value"`
	Action string    `json:"action"`
}

// PublicationChanges returns candidates only. Neither the DNS change log nor
// a reverse pointer establishes a mapping from a zone to an address space.
// Filter on zone access outside this method, after closing the SQLite cursor.
func (l *Linkage) PublicationChanges(ctx context.Context, ip string, at time.Time) ([]PublicationChange, error) {
	reverse, err := dns.ReverseAddr(ip)
	if err != nil {
		return nil, err
	}
	cutoff := at.UTC().Format(time.DateTime)
	rows, err := l.db.QueryContext(ctx, `
        SELECT created_at, zone_id, name, type, value, change_type, rowid AS seq
        FROM dns_zone_changes WHERE type IN ('A','AAAA') AND value=? AND created_at<=?
        UNION ALL
        SELECT created_at, zone_id, name, type, value, change_type, rowid AS seq
        FROM dns_zone_changes WHERE type='PTR' AND name IN (?,?) AND created_at<=?
        ORDER BY created_at DESC,seq DESC LIMIT 50`, ip, cutoff, reverse, strings.TrimSuffix(reverse, "."), cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]PublicationChange, 0)
	for rows.Next() {
		var c PublicationChange
		var seq int64
		if err := rows.Scan(&c.At, &c.ZoneID, &c.Name, &c.Type, &c.Value, &c.Action, &seq); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
