package address

import (
	"database/sql"
	"errors"
)

// ImportNewTx is create-only. A migration may never silently turn an existing
// observation, DHCP lease or free address with metadata into a static claim.
func (m *Manager) ImportNewTx(tx *sql.Tx, space string, req AllocateRequest) (string, error) {
	if req.Status != StatusUsed && req.Status != StatusStatic && req.Status != StatusReserved {
		return "", ErrInvalidStatus
	}
	sub, err := loadSubnet(tx, req.SubnetID)
	if err != nil {
		return "", err
	}
	if sub.SpaceID != space {
		return "", ErrSubnetNotFound
	}
	ip, _, _, err := ParseIP(req.IPAddress, sub.CIDR)
	if err != nil {
		return "", err
	}
	// Small networks are pre-populated with clean available placeholders.
	// They represent empty slots. Never claim a row with operator metadata,
	// observations, a linked record or evidence of an existing allocation.
	var blank bool
	err = tx.QueryRow(`SELECT subnet_id=? AND status='available'
	AND coalesce(mac_address,'')='' AND coalesce(hostname,'')='' AND coalesce(owner,'')=''
	AND coalesce(device,'')='' AND coalesce(location,'')='' AND coalesce(description,'')=''
	AND coalesce(dns_record_id,'')='' AND coalesce(dhcp_lease_id,'')='' AND last_seen IS NULL
	AND observed_state='unknown' AND observed_source='' AND observed_at IS NULL
	AND coalesce(observed_mac,'')='' AND coalesce(observed_hostname,'')=''
	AND allocated_at IS NULL AND allocated_by=''
	AND NOT EXISTS(SELECT 1 FROM ipam_dns_links l WHERE l.address_id=a.id)
	FROM ipam_addresses a WHERE space_id=? AND ip_address=?`, sub.ID, space, ip).Scan(&blank)
	if err == nil && !blank {
		return "", ErrAddressTaken
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	var observed bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM ipam_inventory_observations WHERE space_id=? AND ip_address=?)`, space, ip).Scan(&observed); err != nil {
		return "", err
	}
	if observed {
		return "", ErrAddressTaken
	}
	a, err := m.claimCandidateTx(tx, sub, ip, req.Status, req)
	if err != nil {
		return "", err
	}
	err = insertHistoryTx(tx, historyEntry{SpaceID: space, SubnetID: sub.ID, IPAddress: ip, Action: "allocate", OldStatus: string(StatusAvailable), NewStatus: string(req.Status), Actor: req.Actor, Reason: req.Reason, Source: SourceImport})
	return a.ID, err
}
