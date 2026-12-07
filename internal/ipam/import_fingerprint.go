package ipam

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// ErrImportPlanStale means the preview an operator approved no longer matches
// the state the import would run against. Applying it anyway would make the
// dry run a lie: state changed after the operator read it.
var ErrImportPlanStale = errors.New("import preview is stale")

// importFingerprintVersion changes whenever the covered facts change.
const importFingerprintVersion = "ipamimport/1"

// addressImportFingerprint binds the uploaded bytes to the address rows the
// plan compared against. It deliberately covers the whole parent, not only the
// addresses in the file: a row added elsewhere in the parent can change an
// ownership decision just as much as a change to one of the uploaded rows.
func addressImportFingerprint(q interface {
	Query(query string, args ...any) (*sql.Rows, error)
}, subnetID string, data []byte) (string, error) {
	h := sha256.New()
	fmt.Fprintf(h, "version\t%s\n", importFingerprintVersion)
	fmt.Fprintf(h, "kind\taddresses\nparent\t%s\n", subnetID)
	fmt.Fprintf(h, "upload\t%x\n", sha256.Sum256(data))

	rows, err := q.Query(`
		SELECT ip_address, status, COALESCE(mac_address,''), COALESCE(hostname,''),
		       COALESCE(owner,''), COALESCE(device,''), COALESCE(location,''),
		       COALESCE(description,''), updated_at
		FROM ipam_addresses WHERE subnet_id = ? ORDER BY ip_address`, subnetID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var ip, status, mac, host, owner, device, location, description, updated string
		if err := rows.Scan(&ip, &status, &mac, &host, &owner, &device,
			&location, &description, &updated); err != nil {
			return "", err
		}
		fmt.Fprintf(h, "address\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			ip, status, mac, host, owner, device, location, description, updated)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// subnetImportFingerprint binds the uploaded bytes to the subnets in the
// target space. Overlap and duplicate decisions depend on siblings, not just
// on the rows named in the file.
func subnetImportFingerprint(q interface {
	Query(query string, args ...any) (*sql.Rows, error)
}, spaceID string, data []byte) (string, error) {
	h := sha256.New()
	fmt.Fprintf(h, "version\t%s\n", importFingerprintVersion)
	fmt.Fprintf(h, "kind\tsubnets\nparent\t%s\n", spaceID)
	fmt.Fprintf(h, "upload\t%x\n", sha256.Sum256(data))

	rows, err := q.Query(`
		SELECT id, name, cidr, COALESCE(CAST(vlan_id AS TEXT),''),
		       COALESCE(location,''), COALESCE(description,''),
		       COALESCE(lifecycle_state,'active'), updated_at
		FROM ipam_subnets WHERE space_id = ? ORDER BY cidr, id`, spaceID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var id, name, cidr, vlan, location, description, lifecycle, updated string
		if err := rows.Scan(&id, &name, &cidr, &vlan, &location,
			&description, &lifecycle, &updated); err != nil {
			return "", err
		}
		fmt.Fprintf(h, "subnet\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			id, name, cidr, vlan, location, description, lifecycle, updated)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// checkImportFingerprint refuses an empty or mismatched approval token. A
// missing token is a refusal rather than "skip the check": a client can omit a
// field by accident, and treating that as approval would defeat the guard.
func checkImportFingerprint(expected, actual string) error {
	if strings.TrimSpace(expected) == "" {
		return fmt.Errorf("%w: missing fingerprint", ErrImportPlanStale)
	}
	if expected != actual {
		return fmt.Errorf("%w: preview %s, current %s", ErrImportPlanStale,
			previewShortFingerprint(expected), previewShortFingerprint(actual))
	}
	return nil
}

func previewShortFingerprint(s string) string {
	if len(s) <= 12 {
		return s
	}
	return s[:12]
}
