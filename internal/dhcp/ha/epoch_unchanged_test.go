package ha

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jincaiw/GoDDI/internal/config"
)

// ORB-014: a fence that reports success while the old primary can still serve
// must not produce a promotion, and the owner epoch must be exactly what it was.
//
// The epoch is the number every write carries to prove which node owns the
// lease set. A refused takeover that bumped it would hand the standby an epoch
// the old primary never saw -- the split-brain the fence exists to prevent --
// so "refused" and "unchanged" have to be asserted together, not separately.
func TestARefusedTakeoverLeavesTheEpochUntouched(t *testing.T) {
	staleAfter := 10 * time.Second
	_, _, mirrorStore := startPairWithPeerStaleAfter(t, staleAfter)

	// Wait until this standby has really heard from the peer, so the refusal
	// below is the "peer still answering" one rather than "never heard".
	waitFor(t, "the standby to record the primary's watermarks", func() bool {
		raw, err := mirrorStore.Meta(metaPeerSeqAt)
		return err == nil && strings.TrimSpace(raw) != ""
	})

	// Seed a known non-zero epoch first. Without this the assertion compares 0
	// with 0 and passes no matter what the takeover does -- a vacuous check that
	// looks like coverage. Seeding also matches the real state: a standby in an
	// established pair has observed its primary's epoch.
	const seededEpoch = int64(7)
	if err := setMetaText(mirrorStore.DB, metaOwnerEpoch, "7"); err != nil {
		t.Fatalf("seeding the owner epoch: %v", err)
	}

	before, err := readWatermark(mirrorStore.DB, metaOwnerEpoch)
	if err != nil {
		t.Fatalf("reading the owner epoch before the attempt: %v", err)
	}
	if before != seededEpoch {
		t.Fatalf("seed did not take: epoch is %d, want %d", before, seededEpoch)
	}

	cfg := testConfig(t, "standby")
	cfg.PeerStaleAfter = staleAfter
	op := NewOperator(cfg, mirrorStore)

	// The operator asserts the fence succeeded; the fence is exactly the input
	// this node cannot verify for itself, which is why a live peer still blocks.
	_, err = op.Takeover(TakeoverOptions{Confirmed: true, OldPrimaryCannotWrite: true})
	if !errors.Is(err, ErrPeerStillAnswering) {
		t.Fatalf("a fenced takeover against a live primary = %v, want ErrPeerStillAnswering", err)
	}

	after, err := readWatermark(mirrorStore.DB, metaOwnerEpoch)
	if err != nil {
		t.Fatalf("reading the owner epoch after the refused attempt: %v", err)
	}
	if after != before {
		t.Fatalf("a refused takeover changed the owner epoch from %d to %d", before, after)
	}

	// The same must hold for the other refusal paths: none of them may leave a
	// partial promotion behind.
	for _, tc := range []struct {
		name string
		opts TakeoverOptions
	}{
		{"no confirmation", TakeoverOptions{OldPrimaryCannotWrite: true}},
		{"no fence statement", TakeoverOptions{Confirmed: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			epochBefore, err := readWatermark(mirrorStore.DB, metaOwnerEpoch)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := op.Takeover(tc.opts); err == nil {
				t.Fatalf("Takeover(%+v) succeeded, want a refusal", tc.opts)
			}
			epochAfter, err := readWatermark(mirrorStore.DB, metaOwnerEpoch)
			if err != nil {
				t.Fatal(err)
			}
			if epochAfter != epochBefore {
				t.Fatalf("%s: the epoch moved from %d to %d on a refused takeover",
					tc.name, epochBefore, epochAfter)
			}
			if role, _ := EffectiveRole(cfg, mirrorStore); role != config.HARoleStandby {
				t.Fatalf("%s: the role became %q", tc.name, role)
			}
		})
	}
}
