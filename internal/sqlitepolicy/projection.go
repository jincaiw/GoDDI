package sqlitepolicy

import (
	"context"
	"errors"
	"time"
)

// ProjectionRetry waits before replaying the same durable input in a fresh
// transaction. Never use this for non-idempotent operations or to skip a row.
// A trigger abort may clear after maintenance. Other constraints, corruption
// and application invariants must still stop replay.
func ProjectionRetry(ctx context.Context, err error, attempt int) bool {
	var coded sqliteCoder
	if errors.As(err, &coded) {
		code := coded.Code()
		if code != 1811 && code&255 != sqliteBusy && code&255 != sqliteLocked && code&255 != sqliteFull {
			return false
		}
	} else if !errors.Is(err, ErrBusy) && !errors.Is(err, ErrStorageFull) {
		return false
	}
	timer := time.NewTimer(100 * time.Millisecond << min(max(attempt, 0), 4))
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}
