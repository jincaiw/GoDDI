package ipam

import (
	"strings"
	"testing"
)

// A CSV export is opened in a spreadsheet, where a cell beginning with "=",
// "+", "-" or "@" is a formula rather than text. The values here come from an
// operator or from a DHCP client, so an export that writes them verbatim hands
// whoever opens the file an executable cell. The export must neutralise them
// and the import must give back the original text.
func TestAnExportedAddressCannotCarryAFormula(t *testing.T) {
	db := newTestDB(t)
	seedSpaceAndSubnet(t, db, "space-1", "sn-inj", "192.0.2.0/24")
	ie := NewImportExport(db)
	subnetID := "sn-inj"
	payload := "=HYPERLINK(\"http://attacker.example/x\",\"click\")"

	if _, err := db.Exec(`
		INSERT INTO ipam_addresses
			(id, subnet_id, space_id, ip_address, status, mac_address, hostname,
			 owner, device, location, description, observed_state, created_at, updated_at)
		VALUES ('inj-1', ?, 'space-1', '192.0.2.10', 'used', '02:00:00:00:00:10', ?,
		        '+owner', '-device', '@location', '=1+1', 'unknown', datetime('now'), datetime('now'))`,
		subnetID, payload); err != nil {
		t.Fatal(err)
	}

	data, err := ie.ExportAddressesCSV(subnetID)
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	text := string(data)
	for _, dangerous := range []string{",=HYPERLINK", ",\"=HYPERLINK", ",+owner", ",-device", ",@location", ",=1+1"} {
		if strings.Contains(text, dangerous) {
			t.Fatalf("export left a formula cell reachable as %q in:\n%s", dangerous, text)
		}
	}
	for _, escaped := range []string{"'=HYPERLINK", "'+owner", "'-device", "'@location", "'=1+1"} {
		if !strings.Contains(text, escaped) {
			t.Errorf("export did not escape %q; got:\n%s", escaped, text)
		}
	}

	// The escaped text must survive a round trip: importing the export has to
	// store the original value, not the escaped one.
	report, err := ie.ImportAddressesCSV(subnetID, data)
	if err != nil {
		t.Fatalf("re-import: %v", err)
	}
	if report.Unchanged != 1 {
		t.Fatalf("re-import changed %d rows and updated %d, want the same row unchanged",
			report.Unchanged, report.Updates)
	}
	var hostname string
	if err := db.QueryRow(`SELECT hostname FROM ipam_addresses WHERE ip_address = '192.0.2.10'`).Scan(&hostname); err != nil {
		t.Fatal(err)
	}
	if hostname != payload {
		t.Fatalf("hostname after round trip = %q, want the original %q", hostname, payload)
	}
}

// The subnet export carries operator text too.
func TestAnExportedSubnetCannotCarryAFormula(t *testing.T) {
	db := newTestDB(t)
	seedSpaceAndSubnet(t, db, "space-1", "sn-inj", "198.51.100.0/24")
	ie := NewImportExport(db)
	if _, err := db.Exec(`
		INSERT INTO ipam_subnets (id, space_id, name, cidr, location, description, lifecycle_state, created_at, updated_at)
		VALUES ('inj-s', 'space-1', '=cmd|''/c calc''!A0', '198.51.100.0/24', '@loc', '=1+1', 'active', datetime('now'), datetime('now'))`); err != nil {
		t.Fatal(err)
	}
	data, err := ie.ExportSubnetsCSV("space-1")
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	text := string(data)
	for _, dangerous := range []string{",=cmd", ",@loc", ",=1+1"} {
		if strings.Contains(text, dangerous) {
			t.Fatalf("subnet export left a formula cell %q in:\n%s", dangerous, text)
		}
	}
}
