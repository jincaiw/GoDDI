package subnet

import (
	"context"
	"database/sql"
	"fmt"
	"math/big"
	"net/netip"
)

// Capacity keeps sparse IPv6 prefixes out of the IPv4 denominator. The
// decimal IPv6 capacity is lossless even in clients using JS numbers.
type Capacity struct {
	IPv4         UsageStats `json:"ipv4"`
	Assigned     int64      `json:"assigned"`
	IPv6Prefixes int        `json:"ipv6_prefixes"`
	IPv6Total    string     `json:"ipv6_total"`
	IPv6Occupied int64      `json:"ipv6_occupied"`
}

func usableV4(hostBits int) int64 {
	total := int64(1) << uint(hostBits)
	if hostBits >= 2 {
		total -= 2
	}
	return total
}

// NetworkCapacity counts each live leaf in its own address space once.
// A container has no independent capacity in this report. Only materialised
// exceptions are read from large prefixes, never the entire address range.
func NetworkCapacity(ctx context.Context, db *sql.DB) (*Capacity, error) {
	rows, err := db.QueryContext(ctx, `
 SELECT s.cidr, COUNT(CASE WHEN a.status='used' THEN 1 END),
 COUNT(CASE WHEN a.status='dhcp' THEN 1 END),COUNT(CASE WHEN a.status='static' THEN 1 END),
 COUNT(CASE WHEN a.status='reserved' THEN 1 END),COUNT(CASE WHEN a.status='gateway' THEN 1 END),
 COUNT(CASE WHEN a.status='excluded' THEN 1 END),COUNT(CASE WHEN a.status='conflict' THEN 1 END),
 COUNT(a.status)
 FROM ipam_subnets s JOIN ipam_spaces sp ON s.space_id=sp.id
 LEFT JOIN ipam_addresses a ON a.subnet_id=s.id AND a.status!='available'
 WHERE s.lifecycle_state='active' AND sp.lifecycle_state='active' AND s.kind='SUBNET'
 GROUP BY s.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result Capacity
	var v6 big.Int
	st := &result.IPv4
	st.AvailableDerived = true
	for rows.Next() {
		var cidr string
		var used, dhcp, static, reserved, gateway, excluded, conflict, busy int64
		if err = rows.Scan(&cidr, &used, &dhcp, &static, &reserved, &gateway, &excluded, &conflict, &busy); err != nil {
			return nil, err
		}
		prefix, err := netip.ParsePrefix(cidr)
		if err != nil {
			return nil, err
		}
		if prefix.Addr().Is6() {
			v6.Add(&v6, new(big.Int).Lsh(big.NewInt(1), uint(128-prefix.Bits())))
			result.IPv6Prefixes++
			result.IPv6Occupied += busy
			continue
		}
		total := usableV4(32 - prefix.Bits())
		if busy > total {
			return nil, fmt.Errorf("occupancy exceeds address capacity for %s", cidr)
		}
		st.Total += total
		st.Available += total - busy
		st.Used += used
		st.Static += static
		st.DHCP += dhcp
		st.Reserved += reserved
		st.Gateway += gateway
		st.Excluded += excluded
		st.Conflict += conflict
		st.Unknown += busy - used - dhcp - static - reserved - gateway - excluded - conflict
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	result.Assigned = st.Used + st.Static + st.DHCP
	result.IPv6Total = v6.String()
	return &result, nil
}
