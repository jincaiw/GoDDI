package lease

import (
	"context"
	"errors"
	"fmt"
	"github.com/jincaiw/GoDDI/internal/sqlitepolicy"
	"sync"
	"sync/atomic"
)

var (
	ErrApplierClosed  = errors.New("lease applier: closed")
	ErrApplierFailed  = errors.New("lease applier: failed")
	ErrApplyQueueFull = errors.New("lease applier: queue full")
)

// ApplyFunc applies one already durable WAL event to the SQLite projection.
// The function must make the event and its applied sequence watermark one
// transaction; this component only owns ordering and bounded backpressure.
type ApplyFunc func(context.Context, WALEvent) error

// AsyncApplier serializes WAL events into a bounded asynchronous projection
// queue. It is deliberately storage-agnostic so the transaction boundary stays
// in the caller that owns the SQLite schema and DNS outbox.
type AsyncApplier struct {
	ctx    context.Context
	cancel context.CancelFunc
	queue  chan WALEvent
	apply  ApplyFunc

	mu       sync.RWMutex
	failed   error
	retrying error
	closeErr error
	closed   bool
	applied  atomic.Int64
	started  chan struct{}
	done     chan struct{}
	notify   chan struct{}
	// accepted is the highest sequence submitted for projection, guarded by mu.
	// applied is the highest sequence durably applied. A drain is complete only
	// when applied >= accepted; using len(queue)+inflight had a window where the
	// worker had received an event but not yet marked it in flight, so Wait could
	// report an empty queue while an event was still being applied.
	accepted  int64
	closeOnce sync.Once
}

// NewAsyncApplier starts one ordered worker. applied is the last SQLite
// projection watermark; the first accepted event must be applied+1.
func NewAsyncApplier(parent context.Context, capacity int, applied int64, apply ApplyFunc) (*AsyncApplier, error) {
	if parent == nil {
		return nil, errors.New("lease applier: parent context is nil")
	}
	if capacity <= 0 {
		return nil, fmt.Errorf("lease applier: capacity must be positive")
	}
	if apply == nil {
		return nil, errors.New("lease applier: apply function is nil")
	}
	ctx, cancel := context.WithCancel(parent)
	a := &AsyncApplier{
		ctx:      ctx,
		cancel:   cancel,
		queue:    make(chan WALEvent, capacity),
		apply:    apply,
		started:  make(chan struct{}),
		done:     make(chan struct{}),
		notify:   make(chan struct{}, 1),
		accepted: applied,
	}
	a.applied.Store(applied)
	go a.run()
	return a, nil
}

func (a *AsyncApplier) run() {
	close(a.started)
	defer close(a.done)
	for {
		a.mu.RLock()
		closed := a.closed
		a.mu.RUnlock()
		if closed || a.ctx.Err() != nil {
			a.mu.Lock()
			a.closed = true
			a.mu.Unlock()
			a.signal()
			return
		}
		select {
		case <-a.ctx.Done():
			a.mu.Lock()
			a.closed = true
			a.mu.Unlock()
			a.signal()
			return
		case event, ok := <-a.queue:
			if !ok {
				return
			}
			a.mu.RLock()
			closed = a.closed
			a.mu.RUnlock()
			if closed || a.ctx.Err() != nil {
				a.signal()
				return
			}
			err := a.applyOne(event)
			for attempt := 0; err != nil; attempt++ {
				a.mu.Lock()
				a.retrying = err
				a.mu.Unlock()
				a.signal()
				if !sqlitepolicy.ProjectionRetry(a.ctx, err, attempt) {
					break
				}
				err = a.applyOne(event)
			}
			a.mu.Lock()
			a.retrying = nil
			if err != nil {
				a.failed = err
			}
			a.mu.Unlock()
			a.signal()
			if err != nil {
				a.cancel()
				return
			}
		}
	}
}

func (a *AsyncApplier) applyOne(event WALEvent) error {
	last := a.applied.Load()
	if event.Seq <= last {
		return nil
	}
	if event.Seq != last+1 {
		return fmt.Errorf("%w: expected=%d got=%d", ErrWALGap, last+1, event.Seq)
	}
	if err := a.apply(a.ctx, event); err != nil {
		return fmt.Errorf("%w: seq=%d: %w", ErrApplierFailed, event.Seq, err)
	}
	a.applied.Store(event.Seq)
	return nil
}

// Submit never blocks the DHCP receive loop. The event must already have
// crossed the WAL durable boundary before submission.
func (a *AsyncApplier) Submit(event WALEvent) error {
	if err := validateWALEvent(event); err != nil {
		return err
	}
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return ErrApplierClosed
	}
	if a.failed != nil {
		err := a.failed
		a.mu.Unlock()
		return fmt.Errorf("%w: %v", ErrApplierFailed, err)
	}
	prev := a.accepted
	if event.Seq > a.accepted {
		a.accepted = event.Seq
	}
	a.mu.Unlock()
	select {
	case a.queue <- event:
		a.signal()
		return nil
	default:
		a.mu.Lock()
		if a.accepted == event.Seq {
			a.accepted = prev
		}
		a.mu.Unlock()
		return ErrApplyQueueFull
	}
}

func (a *AsyncApplier) Applied() int64 { return a.applied.Load() }

func (a *AsyncApplier) QueueDepth() int { return len(a.queue) }

func (a *AsyncApplier) Capacity() int { return cap(a.queue) }

func (a *AsyncApplier) Failed() error {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.failed
}

// Wait blocks until the queue is empty and no event is being applied. It is
// a strict drain barrier for work accepted before the call; callers should
// serialize new submissions when they need a fixed cut-off. A closed applier
// is reported as ErrApplierClosed, including when cancellation left queued
// durable work that must be replayed at startup.
func (a *AsyncApplier) Wait(ctx context.Context) error {
	for {
		a.mu.RLock()
		failed := a.failed
		if failed == nil {
			failed = a.retrying
		}
		closed := a.closed
		accepted := a.accepted
		a.mu.RUnlock()
		applied := a.applied.Load()
		if failed != nil {
			return failed
		}
		if applied >= accepted {
			if closed {
				return ErrApplierClosed
			}
			return nil
		}
		// Work accepted before this call is still outstanding. A closed applier
		// reports ErrApplierClosed so the caller knows queued durable work is
		// left for startup replay rather than silently drained.
		if closed {
			return ErrApplierClosed
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-a.done:
		case <-a.notify:
		}
	}
}

func (a *AsyncApplier) signal() {
	select {
	case a.notify <- struct{}{}:
	default:
	}
}

// DrainAndClose waits for all events accepted before the call to finish, then
// stops the worker. Callers must stop submissions before invoking it when they
// need a fixed drain cut-off; durable events remain replayable if draining
// fails or the caller context expires.
func (a *AsyncApplier) DrainAndClose(ctx context.Context) error {
	if ctx == nil {
		return errors.New("lease applier: drain context is nil")
	}
	if err := a.Wait(ctx); err != nil {
		return err
	}
	return a.Close()
}

// Close stops admission and waits for the worker. It is an abortive close:
// queued durable events are left for startup WAL replay rather than discarded.
func (a *AsyncApplier) Close() error {
	a.closeOnce.Do(func() {
		a.mu.Lock()
		a.closed = true
		a.mu.Unlock()
		a.cancel()
		<-a.done
	})
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.closeErr != nil {
		return a.closeErr
	}
	return a.failed
}

// projectionBlock is checked before appending. A submission already durably
// appended when the worker first reports an error must still enter the queue.
func (a *AsyncApplier) projectionBlock() error {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.retrying
}
