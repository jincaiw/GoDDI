package system

import (
	"runtime"
	"testing"
	"time"
)

// Every NewManager used to start a dispatcher goroutine that nothing could
// stop: it parked on the updates channel for the life of the process. A test
// that builds a Manager per case therefore leaked one goroutine per case, and a
// long-lived process that rebuilt its settings manager leaked one per rebuild.
func TestCloseStopsTheDispatcher(t *testing.T) {
	before := runtime.NumGoroutine()
	managers := make([]*Manager, 0, 20)
	for i := 0; i < 20; i++ {
		managers = append(managers, NewManager(nil))
	}
	if got := runtime.NumGoroutine(); got <= before {
		t.Fatalf("20 managers did not start 20 dispatchers: before=%d after=%d", before, got)
	}
	for _, m := range managers {
		m.Close()
	}
	// The dispatchers exit asynchronously; give the scheduler a moment.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= before {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := runtime.NumGoroutine(); got > before {
		t.Fatalf("dispatchers still running after Close: before=%d after=%d", before, got)
	}
}

// Close must be idempotent: shutdown paths and tests both call it.
func TestCloseIsIdempotent(t *testing.T) {
	m := NewManager(nil)
	m.Close()
	m.Close()
}

// A closed Manager must not panic a caller that still holds a reference.
func TestNotifyAfterCloseDoesNotPanic(t *testing.T) {
	m := NewManager(nil)
	m.Close()
	select {
	case m.updates <- settingUpdate{key: "k", value: "v"}:
	case <-time.After(100 * time.Millisecond):
	}
}
