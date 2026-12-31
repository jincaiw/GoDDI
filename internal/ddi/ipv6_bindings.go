package ddi

import (
	"context"
	"database/sql"
	"encoding/hex"
	"net/netip"
	"strconv"
	"strings"
)

type IPv6Binding struct {
	ID         string `json:"id"`
	ScopeID    string `json:"scope_id"`
	PoolID     string `json:"pool_id"`
	Resource   string `json:"resource"`
	DUID       string `json:"duid"`
	IAID       uint32 `json:"iaid"`
	Kind       string `json:"kind"`
	Status     string `json:"status"`
	Generation int64  `json:"generation"`
	Since      string `json:"since"`
	ValidEnd   string `json:"valid_end"`
	Changed    string `json:"changed,omitempty"`
}
type IPv6Leases struct {
	Source    string        `json:"source"`
	Addresses int64         `json:"addresses"`
	Prefixes  int64         `json:"prefixes"`
	Total     int64         `json:"total"`
	Items     []IPv6Binding `json:"items"`
}

type BindingFilter struct {
	DUID, IAID, Resource string
	Page                 int
}

func (f BindingFilter) predicate() (string, []any, error) {
	if f.Page < 1 || f.Page > 1000000 {
		return "", nil, ErrInput
	}
	var args []any
	var q strings.Builder
	if f.DUID != "" {
		key := strings.ToUpper(strings.NewReplacer(":", "", "-", "").Replace(f.DUID))
		if _, err := hex.DecodeString(key); err != nil || len(key) == 0 || len(key) > 260 {
			return "", nil, ErrInput
		}
		q.WriteString(" AND duid=?")
		args = append(args, key)
	}
	if f.IAID != "" {
		n, err := strconv.ParseUint(f.IAID, 10, 32)
		if err != nil {
			return "", nil, ErrInput
		}
		q.WriteString(" AND iaid=?")
		args = append(args, n)
	}
	if f.Resource != "" {
		if strings.Contains(f.Resource, "/") {
			p, err := prefix6(f.Resource)
			if err != nil {
				return "", nil, ErrInput
			}
			q.WriteString(" AND ia_kind='pd' AND address=? AND prefix_len=?")
			args = append(args, p.Addr().String(), p.Bits())
		} else {
			a, err := netip.ParseAddr(f.Resource)
			if err != nil || !validAddr6(a) {
				return "", nil, ErrInput
			}
			q.WriteString(" AND address=?")
			args = append(args, a.String())
		}
	}
	return q.String(), args, nil
}
func validAddr6(a netip.Addr) bool { return a.Is6() && !a.Is4In6() && a.Zone() == "" }

// IPv6History only reads the local serving store. A missing owner is a
// separate state, never evidence of zero utilization.
func IPv6History(ctx context.Context, db *sql.DB, source string, f BindingFilter) (*IPv6Leases, error) {
	where, args, err := f.predicate()
	if err != nil {
		return nil, err
	}
	data := &IPv6Leases{Source: source, Items: []IPv6Binding{}}
	if db == nil {
		return data, nil
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var now string
	if err = tx.QueryRowContext(ctx, "SELECT datetime('now')").Scan(&now); err != nil {
		return nil, err
	}
	err = tx.QueryRowContext(ctx, `SELECT count(*),
 COUNT(CASE WHEN ia_kind='na' AND status='active' AND datetime(valid_end)>? THEN 1 END),
 COUNT(CASE WHEN ia_kind='pd' AND status='active' AND datetime(valid_end)>? THEN 1 END)
 FROM dhcp_v6_bindings WHERE 1=1`+where, append([]any{now, now}, args...)...).Scan(&data.Total, &data.Addresses, &data.Prefixes)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,scope_id,pool_id,address,prefix_len,duid,iaid,ia_kind,generation,
 CASE WHEN status='active' AND datetime(valid_end)<=? THEN 'expired' ELSE status END,
 strftime('%Y-%m-%dT%H:%M:%SZ',lease_start),strftime('%Y-%m-%dT%H:%M:%SZ',valid_end),
 coalesce(strftime('%Y-%m-%dT%H:%M:%SZ',changed_at),'')
 FROM dhcp_v6_bindings WHERE 1=1`+where+` ORDER BY coalesce(changed_at,lease_start) DESC,id DESC LIMIT 50 OFFSET ?`,
		append(append([]any{now}, args...), 50*(f.Page-1))...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var item IPv6Binding
		var bits int
		err = rows.Scan(&item.ID, &item.ScopeID, &item.PoolID, &item.Resource, &bits, &item.DUID, &item.IAID, &item.Kind, &item.Generation, &item.Status, &item.Since, &item.ValidEnd, &item.Changed)
		if err != nil {
			return nil, err
		}
		if item.Kind == "pd" {
			item.Resource += "/" + strconv.Itoa(bits)
		}
		data.Items = append(data.Items, item)
	}
	return data, rows.Err()
}
