package zone

import (
	"database/sql"
	"errors"
	"strings"

	"github.com/miekg/dns"
)

var ErrImportDenied = errors.New("unknown or unauthorized zone")

// ImportBatch keeps ACL checks, record validation and serial history on the
// transaction that will also record the migration receipt.
type ImportBatch struct {
	manager *RecordManager
	tx      *sql.Tx
	zone    Zone
	created []Record
}

func (m *RecordManager) OpenImportTx(tx *sql.Tx, id, user string, roles []string) (*ImportBatch, error) {
	b := &ImportBatch{manager: m, tx: tx}
	z := &b.zone
	err := tx.QueryRow("SELECT id,name,type,default_ttl,serial FROM dns_zones WHERE id=?", id).Scan(&z.ID, &z.Name, &z.Type, &z.DefaultTTL, &z.Serial)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrImportDenied
	}
	if err != nil {
		return nil, err
	}
	perms, err := listZonePermissions(tx, id)
	if err != nil {
		return nil, err
	}
	if !permissionsAllow(perms, user, roles, "view") || !permissionsAllow(perms, user, roles, "modify") || guardZoneWritable(z) != nil {
		return nil, ErrImportDenied
	}
	return b, nil
}
func (b *ImportBatch) Zone() Zone { return b.zone }

// Stage returns an empty id for an exact match. It never replaces an RRset.
func (b *ImportBatch) Stage(opts RecordOptions) (string, error) {
	name := normalizeRecordName(strings.ToLower(opts.Name), b.zone.Name)
	if _, ok := dns.IsDomainName(name); !ok || !dns.IsSubDomain(dns.Fqdn(b.zone.Name), dns.Fqdn(name)) || opts.Name == "" {
		return "", errors.New("invalid record owner")
	}
	ttl := b.zone.DefaultTTL
	if opts.TTL != nil {
		ttl = *opts.TTL
	}
	var storedTTL, priority int
	var enabled bool
	var comment string
	err := b.tx.QueryRow(`SELECT ttl,coalesce(priority,0),enabled,coalesce(comment,'') FROM dns_records
 WHERE zone_id=? AND lower(rtrim(name,'.'))=lower(rtrim(?,'.')) AND type=? AND value=? LIMIT 1`, b.zone.ID, name, opts.Type, opts.Value).Scan(&storedTTL, &priority, &enabled, &comment)
	if err == nil {
		if storedTTL == ttl && priority == intOrZero(opts.Priority) && comment == opts.Comment && enabled {
			return "", nil
		}
		return "", errors.New("record attributes conflict")
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	opts.Name = name
	rec, err := b.manager.insertRecordTx(b.tx, &b.zone, opts)
	if err != nil {
		return "", err
	}
	b.created = append(b.created, *rec)
	return rec.ID, nil
}
func (b *ImportBatch) Journal() error {
	if len(b.created) == 0 {
		return nil
	}
	return journalRecordBatchTx(b.tx, b.zone.ID, b.created)
}

// Changed reports whether this transaction has records to publish.
func (b *ImportBatch) Changed() bool { return len(b.created) > 0 }
