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
	var found string
	err = tx.QueryRow("SELECT id FROM ipam_addresses WHERE space_id=? AND ip_address=?", space, ip).Scan(&found)
	if err == nil {
		return "", ErrAddressTaken
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	a, err := m.claimCandidateTx(tx, sub, ip, req.Status, req)
	if err != nil {
		return "", err
	}
	err = insertHistoryTx(tx, historyEntry{SpaceID: space, SubnetID: sub.ID, IPAddress: ip, Action: "allocate", OldStatus: string(StatusAvailable), NewStatus: string(req.Status), Actor: req.Actor, Reason: req.Reason, Source: SourceImport})
	return a.ID, err
}
