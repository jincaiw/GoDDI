package configver

import (
	"database/sql"
	"errors"
	"testing"
)

// fakeAuthorizer is the coordinator gate under test: it answers from a fixed
// decision rather than running an election, so the test is about the publish
// path and not about the election.
type fakeAuthorizer struct {
	epoch   int64
	err     error
	calls   int
	lastArg int64
}

func (f *fakeAuthorizer) AuthorizePublish(epoch int64) error {
	f.calls++
	f.lastArg = epoch
	return f.err
}

func (f *fakeAuthorizer) Epoch() int64 { return f.epoch }

// A publish the coordinator refuses must not reach the revision store. This is
// the ADR-0005 rule that a superseded leader cannot write, enforced at the one
// path every writer shares rather than only at the HTTP front door.
func TestPublishIsRefusedWhenTheCoordinatorSaysNo(t *testing.T) {
	db := newTestDB(t)
	svc, _ := newScopeService(t, db)
	seedScope(t, db, "scope-1")

	gate := &fakeAuthorizer{epoch: 4, err: errors.New("clustercoord: stale epoch")}
	svc.SetAuthorizer(gate)

	before := countRevisions(t, db)
	_, err := svc.Publish(PublishRequest{
		ResourceType: ResourceDHCPScope,
		ResourceID:   "scope-1",
		Content:      scopeContent(t, nil),
		Epoch:        3,
	})
	if !errors.Is(err, ErrNotAuthorized) {
		t.Fatalf("a refused publish must return ErrNotAuthorized, got %v", err)
	}
	if gate.calls != 1 || gate.lastArg != 3 {
		t.Fatalf("the gate must be asked once with the request epoch, got calls=%d epoch=%d", gate.calls, gate.lastArg)
	}
	if after := countRevisions(t, db); after != before {
		t.Fatalf("a refused publish wrote %d revisions", after-before)
	}
}

// A dry run records nothing, so it is not a write the coordinator has to fence.
// Refusing it would make the preview endpoint unusable on a follower.
func TestDryRunIsNotGated(t *testing.T) {
	db := newTestDB(t)
	svc, _ := newScopeService(t, db)
	seedScope(t, db, "scope-1")
	gate := &fakeAuthorizer{err: errors.New("clustercoord: not the leader")}
	svc.SetAuthorizer(gate)

	if _, err := svc.Publish(PublishRequest{
		ResourceType: ResourceDHCPScope,
		ResourceID:   "scope-1",
		Content:      scopeContent(t, nil),
		DryRun:       true,
	}); err != nil {
		t.Fatalf("a dry run must not need the coordinator: %v", err)
	}
	if gate.calls != 0 {
		t.Fatalf("a dry run asked the coordinator %d times", gate.calls)
	}
}

// A standalone node has no second writer to fence against, so the gate is
// absent and publishing keeps working exactly as before.
func TestStandaloneNodePublishesWithoutACoordinator(t *testing.T) {
	db := newTestDB(t)
	svc, _ := newScopeService(t, db)
	seedScope(t, db, "scope-1")
	if svc.Authorizer() != nil {
		t.Fatal("a new service must start without a coordinator gate")
	}
	if _, err := svc.Publish(PublishRequest{
		ResourceType: ResourceDHCPScope,
		ResourceID:   "scope-1",
		Content:      scopeContent(t, nil),
	}); err != nil {
		t.Fatalf("a standalone node must publish without a coordinator: %v", err)
	}
}

// An authorized publish still works, and the epoch it presented is the one the
// gate saw.
func TestAuthorizedPublishProceedsWithItsEpoch(t *testing.T) {
	db := newTestDB(t)
	svc, _ := newScopeService(t, db)
	seedScope(t, db, "scope-1")
	gate := &fakeAuthorizer{epoch: 7}
	svc.SetAuthorizer(gate)

	if _, err := svc.Publish(PublishRequest{
		ResourceType: ResourceDHCPScope,
		ResourceID:   "scope-1",
		Content:      scopeContent(t, nil),
		Epoch:        7,
	}); err != nil {
		t.Fatalf("an authorized publish must proceed: %v", err)
	}
	if gate.calls != 1 || gate.lastArg != 7 {
		t.Fatalf("gate saw calls=%d epoch=%d, want 1 and 7", gate.calls, gate.lastArg)
	}
}

func countRevisions(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM config_revisions`).Scan(&n); err != nil {
		t.Fatalf("count revisions: %v", err)
	}
	return n
}
