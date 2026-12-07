package server

import (
	"errors"
	"sync"
	"sync/atomic"
)

// Errors returned by the send permit.
var (
	// ErrNoSendPermit means the node is no longer allowed to answer. It is the
	// fencing signal: a node that lost authority has nothing to say.
	ErrNoSendPermit = errors.New("dhcp: no send permit")
	// ErrSendPermitFenced means a permit was requested after fencing began.
	ErrSendPermitFenced = errors.New("dhcp: send permits are fenced")
)

// SendPermit is the right to write one reply to the wire.
//
// A bare boolean is not enough. Fencing starts while a handler is already
// holding permission, so the permit has to be revocable at the moment the
// packet would go out, and a permit taken before fencing must still be able to
// finish. The three obligations R6-016 names are therefore:
//
//   - a permit requested after fencing is refused outright;
//   - a permit already held is revoked at the check, so the socket drains
//     rather than emitting a packet on a node that has lost authority;
//   - the receipt for a drained permit arrives only after the stop, so a
//     caller can tell "the packet went out" from "the packet was withheld".
type SendPermit struct {
	gate *SendPermitGate
	seq  uint64
}

// Release marks the permit finished. It is safe to call more than once and
// safe to call on a revoked permit.
func (p *SendPermit) Release() {
	if p == nil || p.gate == nil {
		return
	}
	p.gate.release(p.seq)
}

// Revoked reports whether this permit was taken away before the packet was
// written. A handler must check it at the socket, not when it acquired the
// permit: fencing can start in between.
func (p *SendPermit) Revoked() bool {
	if p == nil || p.gate == nil {
		return true
	}
	return p.gate.isRevoked(p.seq)
}

// SendPermitGate hands out and revokes send permits.
type SendPermitGate struct {
	mu sync.Mutex
	// fenced is the authoritative state. It is read under the mutex on the
	// acquire path and atomically on the hot check, because the check happens
	// while another goroutine may be fencing.
	fenced atomic.Bool

	nextSeq   uint64
	open      map[uint64]struct{}
	revoked   map[uint64]struct{}
	drained   chan struct{}
	closeOnce sync.Once
}

// NewSendPermitGate returns an open gate.
func NewSendPermitGate() *SendPermitGate {
	return &SendPermitGate{
		open:    make(map[uint64]struct{}),
		revoked: make(map[uint64]struct{}),
		drained: make(chan struct{}),
	}
}

// Acquire requests a permit. After Fence it always refuses.
func (g *SendPermitGate) Acquire() (*SendPermit, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fenced.Load() {
		return nil, ErrSendPermitFenced
	}
	g.nextSeq++
	g.open[g.nextSeq] = struct{}{}
	return &SendPermit{gate: g, seq: g.nextSeq}, nil
}

// Fence stops new permits and revokes every outstanding one. It is idempotent.
// The drain channel closes once every outstanding permit has been released.
func (g *SendPermitGate) Fence() {
	g.mu.Lock()
	if !g.fenced.Load() {
		g.fenced.Store(true)
		for seq := range g.open {
			g.revoked[seq] = struct{}{}
		}
	}
	empty := len(g.open) == 0
	g.mu.Unlock()
	if empty {
		g.closeDrained()
	}
}

// Drained is closed once fencing has begun and no permit is outstanding.
func (g *SendPermitGate) Drained() <-chan struct{} { return g.drained }

// Outstanding reports how many permits have not been released.
func (g *SendPermitGate) Outstanding() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.open)
}

// PermitCount reports how many permits have been handed out, for a test that
// wants to prove a refused request granted nothing.
func (g *SendPermitGate) PermitCount() uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.nextSeq
}

func (g *SendPermitGate) isRevoked(seq uint64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.revoked[seq]
	return ok
}

func (g *SendPermitGate) release(seq uint64) {
	g.mu.Lock()
	delete(g.open, seq)
	delete(g.revoked, seq)
	empty := len(g.open) == 0 && g.fenced.Load()
	g.mu.Unlock()
	if empty {
		g.closeDrained()
	}
}

func (g *SendPermitGate) closeDrained() {
	g.closeOnce.Do(func() { close(g.drained) })
}
