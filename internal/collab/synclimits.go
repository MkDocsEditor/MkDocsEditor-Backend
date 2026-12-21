package collab

import (
	"sync"
	"time"

	"github.com/automerge/automerge-go"
	"golang.org/x/time/rate"
)

// Limits of the sync of one document beyond those of a message (syncscan.go): the changes that
// wait for changes they depend on, and the rate of large messages of a user.

// Bounds of the changes that wait for missing dependencies. The sync protocol sends changes in
// order, so they wait only for a moment (a false positive of the other side's bloom filter);
// Automerge keeps them in memory and in the saved state until their dependencies arrive.
var (
	maxQueuedChanges = 10_000
	maxQueuedOps     = int64(1_000_000)
	maxQueuedBytes   = 16 << 20
)

// Rate of the operations of large messages (above heavySyncMessageOps) of one user: a burst of
// 4 million operations, then 200 000 per second. A message waits for its operations at most
// maxHeavyWait, else it is too large for now.
var (
	heavyOpsPerSecond = rate.Limit(200_000)
	heavyOpsBurst     = 4_000_000
	maxHeavyWait      = 10 * time.Second
)

// depQueue counts the changes of a document that wait for missing dependencies, from the
// messages that left them waiting. It is reset when no dependency is missing.
type depQueue struct {
	changes int
	ops     int64
	bytes   int
}

// full reports whether more waiting changes are not taken
func (q *depQueue) full() bool {
	return q.changes >= maxQueuedChanges || q.ops >= maxQueuedOps || q.bytes >= maxQueuedBytes
}

// update counts the changes of an applied message that wait, or resets the count when nothing
// waits any more. ops and size are those of the message.
func (q *depQueue) update(doc *automerge.Doc, changes []*automerge.Change, ops int64, size int) {
	missing, err := doc.MissingDeps()
	if err != nil || len(missing) == 0 {
		*q = depQueue{}
		return
	}
	waiting := 0
	for _, ch := range changes {
		if _, err := doc.Change(ch.Hash()); err != nil {
			waiting++
		}
	}
	if waiting > 0 {
		q.changes += waiting
		q.ops += ops
		q.bytes += size
	}
}

// dropQueued returns the document without the changes that wait for missing dependencies, a
// fork at its heads, when there are such changes: a client sends them again. For a document
// that is loaded, so a queue saved earlier does not grow over loads.
func dropQueued(doc *automerge.Doc) (*automerge.Doc, error) {
	missing, err := doc.MissingDeps()
	if err != nil || len(missing) == 0 {
		return doc, err
	}
	return doc.Fork(doc.Heads()...)
}

// heavyLimiters are the rate limiters of large messages by user
type heavyLimiters struct {
	mu       sync.Mutex
	limiters map[string]*rate.Limiter
}

// wait waits until the user may send a message of ops operations; false when that takes longer
// than maxHeavyWait
func (h *heavyLimiters) wait(userID string, ops int64, done <-chan struct{}) bool {
	h.mu.Lock()
	if h.limiters == nil {
		h.limiters = map[string]*rate.Limiter{}
	}
	l := h.limiters[userID]
	if l == nil {
		l = rate.NewLimiter(heavyOpsPerSecond, heavyOpsBurst)
		h.limiters[userID] = l
	}
	h.mu.Unlock()
	n := int(min(ops, int64(heavyOpsBurst)))
	r := l.ReserveN(time.Now(), n)
	if !r.OK() {
		return false
	}
	delay := r.Delay()
	if delay > maxHeavyWait {
		r.Cancel()
		return false
	}
	if delay == 0 {
		return true
	}
	t := time.NewTimer(delay)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-done:
		r.Cancel()
		return false
	}
}

// HoldLoadSlots takes every slot of loadSlots and returns the function that gives them back.
// For tests: large sync messages and client documents wait meanwhile.
func HoldLoadSlots() func() {
	for range cap(loadSlots) {
		loadSlots <- struct{}{}
	}
	return func() {
		for range cap(loadSlots) {
			<-loadSlots
		}
	}
}
