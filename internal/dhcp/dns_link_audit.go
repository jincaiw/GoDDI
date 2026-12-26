package dhcp

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/jincaiw/GoDDI/internal/auditlog"
)

// ddnsAuditRecord is one dns_records row, reduced to what identifies it. The
// whole row is not useful in an audit trail; the name, the type and the address
// are what an operator would look up afterwards.
type ddnsAuditRecord struct {
	Name  string `json:"name"`
	Type  string `json:"type"`
	Value string `json:"value"`
}

// AuditActions names the two actions the linkage records. Aliased here so that
// a reader of this package does not have to know where the strings live, while
// there is still exactly one definition of each.
const (
	AuditActionRecordCreate = auditlog.ActionDDNSRecordCreate
	AuditActionRecordDelete = auditlog.ActionDDNSRecordDelete
)

// recordsOwnedByTx is the transaction-safe form. Inside a transaction the read
// must use the same handle, or it waits forever for the single connection the
// transaction holds.
func recordsOwnedByTx(tx *sql.Tx, ownerRef string) ([]ddnsAuditRecord, error) {
	return recordsOwnedByIn(tx, ownerRef)
}

func recordsOwnedByIn(q rowsQuerier, ownerRef string) ([]ddnsAuditRecord, error) {
	if ownerRef == "" {
		return nil, nil
	}
	rows, err := q.Query(`
		SELECT name, type, value FROM dns_records
		WHERE owner = 'dhcp' AND owner_ref = ?
		ORDER BY type, name`, ownerRef)
	if err != nil {
		return nil, err
	}
	var out []ddnsAuditRecord
	for rows.Next() {
		var r ddnsAuditRecord
		if err := rows.Scan(&r.Name, &r.Type, &r.Value); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, r)
	}
	err = rows.Err()
	rows.Close()
	return out, err
}

func encodeAuditRecords(records []ddnsAuditRecord) string {
	if len(records) == 0 {
		return ""
	}
	encoded, err := json.Marshal(records)
	if err != nil {
		// Marshal cannot fail on this shape, but an audit column that silently
		// becomes empty because of a serialisation surprise is worse than a
		// readable fallback.
		return fmt.Sprintf("%d records (not serialisable: %v)", len(records), err)
	}
	return string(encoded)
}

func (dl *DNSLink) auditRecordChangeTx(tx *sql.Tx, e DNSEvent, action, oldValue, newValue string) {
	dl.auditRecordChangeIn(tx, e, action, oldValue, newValue)
}

func (dl *DNSLink) auditRecordChangeIn(db auditlog.Execer, e DNSEvent, action, oldValue, newValue string) {
	if _, err := auditlog.AppendIn(db, auditlog.Entry{
		UserID:       "dhcp",
		Username:     "dhcp",
		Action:       action,
		ResourceType: auditlog.ResourceRecord,
		ResourceID:   e.LeaseID,
		Detail: fmt.Sprintf("hostname=%s ip=%s generation=%d",
			e.Hostname, e.IPAddress, e.Generation),
		OldValue: oldValue,
		NewValue: newValue,
	}); err != nil {
		slog.Error("dhcp_dns_link: failed to write the audit entry for a record change",
			"action", action, "lease_id", e.LeaseID, "ip", e.IPAddress, "error", err)
	}
}
