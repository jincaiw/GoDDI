package hierarchy

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	goddiassets "github.com/jincaiw/GoDDI"
	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/database"
	_ "modernc.org/sqlite"
)

// The tests run against the real shipped migrations, so a hierarchy rule that
// only exists in this package but not in the schema is caught here.
func newHierarchyDB(t *testing.T) *sql.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "control.db")
	cfg := config.DatabaseConfig{Driver: "sqlite", DSN: path}
	wrapper, err := database.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := wrapper.RunMigrationsFS(goddiassets.Migrations()); err != nil {
		t.Fatalf("apply shipped migrations: %v", err)
	}
	_ = wrapper.Close()

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`INSERT INTO ipam_spaces (id, name) VALUES ('sp1', 'space one')`); err != nil {
		t.Fatal(err)
	}
	return db
}

func insertNode(t *testing.T, db *sql.DB, id, cidr, parent string, kind Kind) {
	t.Helper()
	var parentArg interface{}
	if parent != "" {
		parentArg = parent
	}
	if _, err := db.Exec(`
		INSERT INTO ipam_subnets (id, space_id, name, cidr, parent_id, kind)
		VALUES (?, 'sp1', ?, ?, ?, ?)`, id, id, cidr, parentArg, string(kind)); err != nil {
		t.Fatalf("insert %s: %v", id, err)
	}
}

// A container strictly contains a child; a child that is equal to or larger
// than its parent is refused.
func TestAChildMustBeStrictlyContained(t *testing.T) {
	db := newHierarchyDB(t)
	insertNode(t, db, "root", "10.0.0.0/8", "", Container)
	m := New(db)

	if err := m.ValidateCreate("sp1", "root", "10.1.0.0/16", Leaf); err != nil {
		t.Fatalf("a contained leaf must be legal: %v", err)
	}
	for _, cidr := range []string{"10.0.0.0/8", "0.0.0.0/0", "192.168.0.0/16"} {
		if err := m.ValidateCreate("sp1", "root", cidr, Leaf); !errors.Is(err, ErrNotContained) {
			t.Errorf("%s err = %v, want ErrNotContained", cidr, err)
		}
	}
}

// A parent must be a container: a leaf cannot have children.
func TestAParentMustBeAContainer(t *testing.T) {
	db := newHierarchyDB(t)
	insertNode(t, db, "leaf", "10.1.0.0/16", "", Leaf)
	m := New(db)
	if err := m.ValidateCreate("sp1", "leaf", "10.1.1.0/24", Leaf); !errors.Is(err, ErrNotContainer) {
		t.Fatalf("err = %v, want ErrNotContainer", err)
	}
}

// Two sibling leaves may not overlap, and a leaf may not overlap another leaf
// anywhere in the space.
func TestLeavesMayNotOverlap(t *testing.T) {
	db := newHierarchyDB(t)
	insertNode(t, db, "root", "10.0.0.0/8", "", Container)
	insertNode(t, db, "a", "10.1.0.0/16", "root", Leaf)
	m := New(db)

	if err := m.ValidateCreate("sp1", "root", "10.1.128.0/17", Leaf); !errors.Is(err, ErrLeafOverlap) {
		t.Fatalf("err = %v, want ErrLeafOverlap", err)
	}
	if err := m.ValidateCreate("sp1", "root", "10.2.0.0/16", Leaf); err != nil {
		t.Fatalf("a disjoint leaf must be legal: %v", err)
	}
}

// A container does not allocate addresses itself.
func TestAContainerDoesNotAllocate(t *testing.T) {
	db := newHierarchyDB(t)
	insertNode(t, db, "root", "10.0.0.0/8", "", Container)
	insertNode(t, db, "leaf", "10.1.0.0/16", "root", Leaf)
	m := New(db)

	if err := m.ValidateAllocation("root"); !errors.Is(err, ErrCannotAllocate) {
		t.Fatalf("container allocation err = %v, want ErrCannotAllocate", err)
	}
	if err := m.ValidateAllocation("leaf"); err != nil {
		t.Fatalf("a leaf must be allocatable: %v", err)
	}
}

// A parent reference may not form a cycle.
func TestAParentCycleIsRefused(t *testing.T) {
	db := newHierarchyDB(t)
	insertNode(t, db, "root", "10.0.0.0/8", "", Container)
	insertNode(t, db, "mid", "10.1.0.0/16", "root", Container)
	insertNode(t, db, "leaf", "10.1.1.0/24", "mid", Leaf)
	m := New(db)

	if err := m.ValidateParentChange("root", "leaf"); !errors.Is(err, ErrCycle) {
		t.Fatalf("err = %v, want ErrCycle", err)
	}
	if err := m.ValidateParentChange("leaf", "leaf"); !errors.Is(err, ErrCycle) {
		t.Fatalf("self-parent err = %v, want ErrCycle", err)
	}
}

// A container with active descendants cannot be removed, and the reason names
// the descendant count rather than a generic failure.
func TestAContainerWithActiveChildrenCannotBeRemoved(t *testing.T) {
	db := newHierarchyDB(t)
	insertNode(t, db, "root", "10.0.0.0/8", "", Container)
	insertNode(t, db, "leaf", "10.1.0.0/16", "root", Leaf)
	m := New(db)

	if err := m.ValidateRemoval("root", nil); !errors.Is(err, ErrHasDescendants) {
		t.Fatalf("err = %v, want ErrHasDescendants", err)
	}
}

// An active hold inside the prefix blocks removal even when no child remains:
// a hold is a promise that outlives the row that created it.
func TestAnActiveHoldBlocksRemoval(t *testing.T) {
	db := newHierarchyDB(t)
	insertNode(t, db, "leaf", "10.1.0.0/16", "", Leaf)

	holds, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "holds.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = holds.Close() })
	if _, err := holds.Exec(`
		CREATE TABLE resource_hold (hold_id TEXT PRIMARY KEY, space_id TEXT, family INTEGER,
			lo BLOB, hi BLOB, binding_id TEXT, revision INTEGER)`); err != nil {
		t.Fatal(err)
	}
	// 10.1.0.0/16 as 16-byte IPv6-mapped form.
	lo := []byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff, 10, 1, 0, 0}
	hi := []byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff, 10, 1, 255, 255}
	if _, err := holds.Exec(`
		INSERT INTO resource_hold (hold_id, space_id, family, lo, hi, binding_id, revision)
		VALUES ('h1', 'sp1', 4, ?, ?, 'b1', 1)`, lo, hi); err != nil {
		t.Fatal(err)
	}
	m := New(db)
	if err := m.ValidateRemoval("leaf", holds); !errors.Is(err, ErrHasHold) {
		t.Fatalf("err = %v, want ErrHasHold", err)
	}
}
