package server6

import (
	"sync"
	"testing"

	"github.com/insomniacslk/dhcp/dhcpv6"
)

func TestServerIDFollowsLeaseDatabase(t *testing.T) {
	ctx := t.Context()
	first := &SQLStore{DB: newSQLTestDB(t, "east")}
	second := &SQLStore{DB: newSQLTestDB(t, "west")}
	for _, store := range []*SQLStore{first, second} {
		applyDataplaneMigrations(t, store.DB)
		store.DB.SetMaxOpenConns(1)
	}
	const n = 8
	var ids [n]ServerID
	var group sync.WaitGroup
	for i := range ids {
		group.Go(func() {
			id, err := first.ServerID(ctx)
			if err != nil {
				t.Errorf("first start: %v", err)
				return
			}
			ids[i] = id
		})
	}
	group.Wait()
	if t.Failed() {
		return
	}
	for _, id := range ids {
		if id.DUID.DUIDType() != dhcpv6.DUID_UUID || !duidEqual(id.DUID, ids[0].DUID) {
			t.Fatal("inconsistent DUIDs returned during concurrent startup")
		}
	}
	west, err := second.ServerID(ctx)
	if err != nil || duidEqual(ids[0].DUID, west.DUID) {
		t.Fatal("two independent stores must not share a DUID", err)
	}
	if _, err := first.DB.ExecContext(ctx, "UPDATE dataplane_meta SET value='broken' WHERE key=?", serverUUIDKey); err != nil {
		t.Fatal(err)
	}
	if _, err := first.ServerID(ctx); err == nil {
		t.Fatal("accepted malformed identity")
	}
	var stored string
	if err := first.DB.QueryRowContext(ctx, "SELECT value FROM dataplane_meta WHERE key=?", serverUUIDKey).Scan(&stored); err != nil || stored != "broken" {
		t.Fatal("silently changed an existing identity", err)
	}
}
