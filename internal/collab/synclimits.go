package collab

import (
	"log"
	"sync"
	"testing"
	"time"

	"github.com/automerge/automerge-go"
	"golang.org/x/time/rate"
)

// Limits of the sync of one document beyond those of a message (syncscan.go): the changes that
// wait for changes they depend on, and the rate of large messages of a user.

// Bounds of the changes that wait for missing dependencies. The sync protocol sends changes in
// order, so they wait only for a moment (a false positive of the other side's bloom filter);
// Automerge keeps them in memory and in the saved state until their dependencies arrive. A
// connection whose changes wait above connWaiting is closed; when all waiting changes of a
// document are above docWaiting, the document drops them (the clients send them again), so no
// one connection can block the others.
var (
	connWaiting = waitLimits{changes: 1_000, ops: 100_000, bytes: 4 << 20}
	docWaiting  = waitLimits{changes: 10_000, ops: 1_000_000, bytes: 16 << 20}
)

// waitLimits are bounds of waiting changes
type waitLimits struct {
	changes int
	ops     int64
	bytes   int
}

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

// over reports whether the waiting changes reach the limits
func (q *depQueue) over(lim waitLimits) bool {
	return q.changes >= lim.changes || q.ops >= lim.ops || q.bytes >= lim.bytes
}

// waitingIn counts the changes of an applied message that wait for missing dependencies in doc;
// -1 when nothing waits in doc any more
func waitingIn(doc *automerge.Doc, changes []*automerge.Change) int {
	if !hasWaiting(doc) {
		return -1
	}
	waiting := 0
	for _, ch := range changes {
		if _, err := doc.Change(ch.Hash()); err != nil {
			waiting++
		}
	}
	return waiting
}

// hasWaiting reports whether changes of doc wait for missing dependencies
func hasWaiting(doc *automerge.Doc) bool {
	missing, err := doc.MissingDeps()
	if err != nil {
		log.Printf("Unable to read the missing dependencies of a document: %v", err)
		return true
	}
	return len(missing) > 0
}

// add counts waiting changes of a message (ops and size are those of the message), or resets
// the count when nothing waits (waiting -1)
func (q *depQueue) add(waiting int, ops int64, size int) {
	switch {
	case waiting < 0:
		*q = depQueue{}
	case waiting > 0:
		q.changes += waiting
		q.ops += ops
		q.bytes += size
	}
}

// forkAtHeads is a copy of a document without the changes that wait for missing dependencies
var forkAtHeads = func(doc *automerge.Doc) (*automerge.Doc, error) {
	return doc.Fork(doc.Heads()...)
}

// dropWaiting returns the document without the changes that wait for missing dependencies, when
// there are such changes: the clients send them again. A document that cannot be copied stays
// as it is (logged): the waiting changes cost memory, not correctness.
func dropWaiting(path string, doc *automerge.Doc) *automerge.Doc {
	missing, err := doc.MissingDeps()
	if err == nil && len(missing) == 0 {
		return doc
	}
	var fork *automerge.Doc
	if err == nil {
		fork, err = forkAtHeads(doc)
	}
	if err != nil {
		log.Printf("Unable to drop the waiting changes of %s, keeping them: %v", path, err)
		return doc
	}
	log.Printf("Dropped the changes of %s that waited for missing dependencies", path)
	return fork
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
	if !testing.Testing() {
		panic("HoldLoadSlots is for tests")
	}
	for range cap(loadSlots) {
		loadSlots <- struct{}{}
	}
	return func() {
		for range cap(loadSlots) {
			<-loadSlots
		}
	}
}

// countWaitingLocked counts the changes of an applied message of the editor c that wait for
// missing dependencies, for c and for the document. When the waiting changes of all connections
// are too many, the document drops them. It reports whether too many changes of c wait: the
// caller closes c. Caller holds mu.
func (ds *docSession) countWaitingLocked(c *wsConn, changes []*automerge.Change, ops int64, size int) bool {
	waiting := waitingIn(ds.doc, changes)
	if waiting < 0 {
		// nothing waits in the document any more
		ds.waiting = depQueue{}
		for other := range ds.conns {
			if other.shadow == nil {
				other.waiting = depQueue{}
			}
		}
		return false
	}
	c.waiting.add(waiting, ops, size)
	ds.waiting.add(waiting, ops, size)
	tooMany := c.waiting.over(connWaiting)
	if ds.waiting.over(docWaiting) {
		ds.dropWaitingLocked()
	}
	return tooMany
}

// dropWaitingLocked replaces the document by a copy without the changes that wait for missing
// dependencies, and starts the sync of every editor again, so the clients send the changes they
// still have. Readers sync with their own shadow and keep it. Caller holds mu.
func (ds *docSession) dropWaitingLocked() {
	doc := dropWaiting(ds.meta.Path, ds.doc)
	if doc == ds.doc {
		return
	}
	ds.doc = doc
	ds.waiting = depQueue{}
	for c := range ds.conns {
		if c.shadow == nil {
			c.waiting = depQueue{}
			c.syncState = automerge.NewSyncState(doc)
		}
	}
	for c := range ds.conns {
		c.syncLocked()
	}
}
