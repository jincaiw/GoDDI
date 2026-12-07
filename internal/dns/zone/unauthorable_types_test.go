package zone

import (
	"path/filepath"
	"testing"

	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/dataplane"
)

// R11-013: a signature-derived record is produced by signing the zone, not
// authored. A hand-written RRSIG either fails to verify or, worse, verifies
// against a key the zone does not use and makes a resolver accept forged data;
// NSEC and NSEC3 are the same kind of artefact. A meta type describes a DNS
// message rather than zone data, so a zone file containing one is malformed.
func TestSignatureDerivedAndMetaTypesCannotBeWritten(t *testing.T) {
	store, err := dataplane.Open(config.DataPlaneZone, filepath.Join(t.TempDir(), "zones.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	zs := NewStore(store.DB)
	defer zs.Close()
	zm := NewZoneManager(store.DB, zs)
	rm := NewRecordManager(store.DB, zs, zm)
	z, err := zm.CreateZone(ZoneOptions{Name: "sig.test", Type: string(ZoneTypePrimary)})
	if err != nil {
		t.Fatal(err)
	}

	value := "A 8 2 3600 20300101000000 20300101000000 12345 sig.test. abcdef"
	for _, rtype := range []string{"RRSIG", "NSEC", "NSEC3"} {
		t.Run("create/"+rtype, func(t *testing.T) {
			if _, err := rm.CreateRecord(z.ID, RecordOptions{Name: "www", Type: rtype, Value: value}); err == nil {
				t.Fatalf("a %s record was written by hand", rtype)
			}
		})
		t.Run("batch/"+rtype, func(t *testing.T) {
			if _, err := rm.BatchCreateRecords(z.ID, []RecordOptions{
				{Name: "www", Type: rtype, Value: value},
			}); err == nil {
				t.Fatalf("a %s record was written by hand through the batch path", rtype)
			}
		})
	}
	for _, rtype := range []string{"OPT", "TSIG", "TKEY", "AXFR", "IXFR", "ANY"} {
		t.Run("meta/"+rtype, func(t *testing.T) {
			if _, err := rm.CreateRecord(z.ID, RecordOptions{Name: "www", Type: rtype, Value: "x"}); err == nil {
				t.Fatalf("the meta type %s was accepted as zone data", rtype)
			}
		})
	}

	// An ordinary type is still writable, so the guard cannot pass by refusing
	// everything.
	if _, err := rm.CreateRecord(z.ID, RecordOptions{Name: "www", Type: "A", Value: "192.0.2.10"}); err != nil {
		t.Fatalf("an ordinary A record was refused: %v", err)
	}
}

// A zone signed by this server still publishes its own RRSIG and NSEC records:
// only the operator-facing write path is closed, not the signer.
func TestTheSignerIsNotAffectedByTheWriteGuard(t *testing.T) {
	for _, rtype := range []string{"RRSIG", "NSEC", "NSEC3"} {
		if !SupportedRecordTypes[rtype] {
			t.Fatalf("%s was removed from the supported set; the signer needs it", rtype)
		}
	}
}
