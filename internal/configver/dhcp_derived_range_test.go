package configver

import (
	"testing"
)

// M3: a v2 draft names the subnet by id and carries no explicit range, so
// Validate returns early -- it cannot compute the range without a transaction.
// Apply then derives the range from the subnet and, before this was fixed, wrote
// it without checking anything. A negative or inverted lease timer reached the
// database and the revision was recorded as applied.
//
// The fix re-runs the same validation in Apply, where the derived range finally
// exists. This test drives the real adapter against the real migration schema.
func TestASubnetDerivedScopeIsValidatedBeforeItIsWritten(t *testing.T) {
	db := newTestDB(t)
	ctx := t.Context()

	// An IPAM subnet for the v2 draft to name.
	if _, err := db.Exec(`INSERT INTO ipam_spaces (id, name) VALUES ('sp1', 'space')`); err != nil {
		t.Fatalf("insert space: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO ipam_subnets (id, space_id, name, cidr, lifecycle_state)
		VALUES ('sn1', 'sp1', 'subnet', '10.20.0.0/24', 'active')`); err != nil {
		t.Fatalf("insert subnet: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip)
		VALUES ('sc1', 'placeholder', '10.20.0.0/24', '10.20.0.10', '10.20.0.20')`); err != nil {
		t.Fatalf("insert scope: %v", err)
	}

	adapter := NewDHCPScopeAdapter()

	// Validate accepts it: no range is present, so the deep check is skipped.
	content := `{"name":"derived","subnetId":"sn1","leaseSeconds":-1}`
	if err := adapter.Validate([]byte(content)); err != nil {
		t.Fatalf("Validate refused the subnet-derived shape, which is the shape the v2 API produces: %v", err)
	}

	// Apply must refuse it: the derived range exists now, and a negative lease
	// time is not a value that may be written.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	applyErr := adapter.Apply(tx, "sc1", []byte(content))
	tx.Rollback()
	if applyErr == nil {
		t.Fatal("a negative lease_time reached the database through the subnet-derived path")
	}

	// And the control: a well-formed derived scope is accepted, so the refusal
	// above is not simply "Apply always fails for this shape".
	good := `{"name":"derived","subnetId":"sn1","leaseSeconds":3600,"max_lease_time":7200}`
	tx2, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	applyErr2 := adapter.Apply(tx2, "sc1", []byte(good))
	tx2.Commit()
	if applyErr2 != nil {
		t.Fatalf("a well-formed subnet-derived scope was refused: %v", applyErr2)
	}
	var start, end string
	if err := db.QueryRow(`SELECT start_ip, end_ip FROM dhcp_scopes WHERE id = 'sc1'`).Scan(&start, &end); err != nil {
		t.Fatal(err)
	}
	if start == "" || end == "" {
		t.Fatalf("the derived range was not written: start=%q end=%q", start, end)
	}
}
