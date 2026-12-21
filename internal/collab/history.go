package collab

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/metrics"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
	automerge "github.com/automerge/automerge-go"
)

// The size of Automerge histories and their compaction into a new epoch, see
// docs/sync-protocol.md "History size and compaction".

const (
	// defaultCompactionDelay is how long a page waits in the queue before it is compacted
	defaultCompactionDelay = 5 * time.Minute
	// compactionRetryDelay is the wait after a compaction found the archive lock taken
	compactionRetryDelay = time.Minute
	// defaultMaintenancePeriod is how often archives expire and large pages are queued again
	defaultMaintenancePeriod = 24 * time.Hour

	// markerPrefix starts the message of a transfer marker: "epoch-transfer <epoch> <heads>"
	markerPrefix = "epoch-transfer "
)

// HistoryLimits are the thresholds of the history size
type HistoryLimits struct {
	// WarnOperations logs pages with at least this many operations, 0 never
	WarnOperations int64
	// CompactOperations compacts pages with at least this many operations, 0 never
	CompactOperations int64
	// CompactInterval is the least time between two compactions of a page
	CompactInterval time.Duration
	// ArchiveRetention is how long an archived epoch is kept
	ArchiveRetention time.Duration
}

// historyState is the part of the sync server that deals with history sizes
type historyState struct {
	mu      sync.Mutex
	limits  HistoryLimits
	started bool
	// due are the queued compactions by uuid
	due  map[string]time.Time
	wake chan struct{}
	// done is closed when the workers stopped, nil if they never started
	done chan struct{}

	locksMu sync.Mutex
	// locks are the archive locks by uuid
	locks map[string]*sync.Mutex

	uploadsMu sync.Mutex
	// uploads are the exchanges with clients of archived epochs by account: one per page at
	// a time, and a pause of that page after a costly one
	uploads map[string]*accountUploads
}

// accountUploads is the state of the archive exchanges of an account
type accountUploads struct {
	// active are the uuids of its running exchanges
	active map[string]bool
	// until are the ends of the pauses after costly exchanges, by uuid
	until map[string]time.Time
}

// archiveLoad allows one archived epoch in memory at a time, on top of a slot of loadSlots
var archiveLoad = make(chan struct{}, 1)

// StartHistory sets the limits of history sizes and starts the compaction worker and the daily
// maintenance of the archives. Call it once, after SetReservations and SetChangeRecorder.
func (s *SyncServer) StartHistory(limits HistoryLimits) {
	h := &s.history
	h.mu.Lock()
	defer h.mu.Unlock()
	h.limits = limits
	if h.started {
		return
	}
	h.started = true
	h.done = make(chan struct{})
	var workers sync.WaitGroup
	workers.Go(s.compactionWorker)
	workers.Go(s.maintenanceLoop)
	go func() {
		workers.Wait()
		close(h.done)
	}()
}

// historyLimits returns the current limits
func (s *SyncServer) historyLimits() HistoryLimits {
	s.history.mu.Lock()
	defer s.history.mu.Unlock()
	return s.history.limits
}

// stopHistory waits for the workers, after s.stop was closed
func (s *SyncServer) stopHistory() {
	s.history.mu.Lock()
	done := s.history.done
	s.history.mu.Unlock()
	if done != nil {
		<-done
	}
}

// archiveLock returns the lock of the archives of a uuid: compactions, uploads, transfers and the
// expiry of its archives take it, before any other lock
func (s *SyncServer) archiveLock(uuid string) *sync.Mutex {
	h := &s.history
	h.locksMu.Lock()
	defer h.locksMu.Unlock()
	if h.locks == nil {
		h.locks = map[string]*sync.Mutex{}
	}
	l := h.locks[uuid]
	if l == nil {
		l = &sync.Mutex{}
		h.locks[uuid] = l
	}
	return l
}

// countLimits are limits of a scan that only counts: the server's own states are not refused
func countLimits() docLimits {
	return docLimits{ops: 1 << 50, changes: 1 << 50, actors: 1 << 30, inflated: 1 << 40}
}

// countOperations returns the operations of a saved state, as the pre-load scan counts them
func countOperations(state []byte) (int64, error) {
	counts, err := scanDocument(state, countLimits())
	if err != nil {
		return 0, err
	}
	return counts.ops, nil
}

// noteOperationsLocked records the operation count of a saved state of the session, and logs
// a page that reaches the warning. Caller holds ds.mu.
func (ds *docSession) noteOperationsLocked(state []byte) {
	ops, err := countOperations(state)
	if err != nil {
		log.Printf("Unable to count the operations of %s: %v", ds.meta.Path, err)
		return
	}
	before := ds.meta.Operations
	ds.meta.Operations = ops
	metrics.DocumentOperations.Observe(float64(ops))
	if warn := ds.server.historyLimits().WarnOperations; warn > 0 && before < warn && ops >= warn {
		log.Printf("The history of %s has %d operations, at least %d: loading it gets slow", ds.meta.Path, ops, warn)
	}
}

// warnLoadedSize logs a page with a large history that is being loaded
func (s *SyncServer) warnLoadedSize(relPath string, ops int64) {
	if warn := s.historyLimits().WarnOperations; warn > 0 && ops >= warn {
		log.Printf("Loading %s, whose history has %d operations", relPath, ops)
	}
}

// noteUnloaded queues the compaction of a document that unloads with a large history. It takes
// no lock of the sync server.
func (s *SyncServer) noteUnloaded(meta *DocumentMeta) {
	limits := s.historyLimits()
	if limits.CompactOperations <= 0 || meta.Operations < limits.CompactOperations {
		return
	}
	s.queueCompaction(meta.UUID, time.Now().Add(s.CompactionDelay))
}

// queueCompaction queues the compaction of a document at the given time, or earlier if it is
// queued already for an earlier time
func (s *SyncServer) queueCompaction(uuid string, at time.Time) {
	h := &s.history
	h.mu.Lock()
	if h.due == nil {
		h.due = map[string]time.Time{}
	}
	if current, ok := h.due[uuid]; !ok || at.Before(current) {
		h.due[uuid] = at
	}
	wake := h.wakeLocked()
	h.mu.Unlock()
	select {
	case wake <- struct{}{}:
	default:
	}
}

func (h *historyState) wakeLocked() chan struct{} {
	if h.wake == nil {
		h.wake = make(chan struct{}, 1)
	}
	return h.wake
}

// compactionWorker compacts the queued documents one at a time, when they are due
func (s *SyncServer) compactionWorker() {
	h := &s.history
	for {
		h.mu.Lock()
		wake := h.wakeLocked()
		uuid, at := "", time.Time{}
		for u, t := range h.due {
			if uuid == "" || t.Before(at) {
				uuid, at = u, t
			}
		}
		h.mu.Unlock()
		wait := time.Hour
		if uuid != "" {
			wait = time.Until(at)
		}
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-s.stop:
				timer.Stop()
				return
			case <-wake:
				timer.Stop()
				continue
			case <-timer.C:
				continue
			}
		}
		select {
		case <-s.stop:
			return
		default:
		}
		h.mu.Lock()
		delete(h.due, uuid)
		h.mu.Unlock()
		s.compact(uuid)
	}
}

// compactionHook is called by compactions at their stages, for tests only. It is a package
// variable: tests that set it must not run in parallel with other compactions.
var compactionHook func(stage string, uuid string)

func callCompactionHook(stage string, uuid string) {
	if compactionHook != nil {
		compactionHook(stage, uuid)
	}
}

// errCompactionSkipped is a page that does not qualify for a compaction now
var errCompactionSkipped = errors.New("skipped")

// compact compacts the history of a document into a new epoch, if it still qualifies
func (s *SyncServer) compact(uuid string) {
	start := time.Now()
	lock := s.archiveLock(uuid)
	if !lock.TryLock() {
		s.queueCompaction(uuid, time.Now().Add(compactionRetryDelay))
		return
	}
	defer lock.Unlock()
	meta, err := s.compactLocked(uuid)
	switch {
	case errors.Is(err, errCompactionSkipped):
	case errors.Is(err, ErrStateChanged):
		metrics.DocumentCompactions.WithLabelValues(metrics.ResultAborted).Inc()
		log.Printf("Aborted the compaction of %s: it changed meanwhile", uuid)
	case err != nil:
		metrics.DocumentCompactions.WithLabelValues(metrics.ResultError).Inc()
		log.Printf("Unable to compact the history of %s: %v", uuid, err)
	default:
		metrics.DocumentCompactions.WithLabelValues(metrics.ResultOK).Inc()
		s.logSyncEvent(SyncEvent{Kind: SyncEventCompacted, Path: meta.Path, DurationMs: milliseconds(start)})
		s.refreshArchiveGauges()
	}
}

// compactLocked runs a compaction. The caller holds the archive lock of the uuid.
func (s *SyncServer) compactLocked(uuid string) (*DocumentMeta, error) {
	limits := s.historyLimits()
	if limits.CompactOperations <= 0 {
		return nil, errCompactionSkipped
	}
	// 1. what to compact, under the lock of the sync server
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, errCompactionSkipped
	}
	meta := s.store.ByUUID(uuid)
	if meta == nil || s.sessions[meta.Path] != nil || meta.Operations < limits.CompactOperations ||
		!meta.CompactedAt.IsZero() && time.Since(meta.CompactedAt) < limits.CompactInterval ||
		s.reservations != nil && s.reservations.HasRenameRecords(uuid) {
		s.mu.Unlock()
		return nil, errCompactionSkipped
	}
	generation := s.store.Generation(uuid)
	_, saved, err := s.store.Load(meta.Path)
	var fileText string
	if err == nil {
		var abs string
		if abs, err = s.absPath(meta.Path); err == nil {
			var data []byte
			if data, err = os.ReadFile(abs); err == nil {
				fileText = wiki.NormalizeLineEndings(string(data))
			}
		}
	}
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}

	// 2. text and authorship at the current heads, in an authorship slot
	state, oldDoc, err := s.replayWithDoc(uuid, meta.Epoch, saved)
	if err != nil {
		return nil, err
	}
	// the disk base heads may be older: changes that leave the text as it is write no file
	if state.text != fileText {
		// an external change waits to be merged, or the text was not written: the next load
		// does that, and the next unload queues the page again
		return nil, errCompactionSkipped
	}
	if n := int64(utf8.RuneCountInString(state.text) + len(state.runs) + 2); n >= limits.CompactOperations/2 {
		log.Printf("Not compacting %s: its text alone has %d operations", meta.Path, n)
		return nil, errCompactionSkipped
	}
	oldHeads := oldDoc.Heads()
	at := newestTime(oldDoc, oldHeads)
	oldDoc = nil

	// 3. the new epoch
	newDoc, err := s.buildEpoch(state, meta.Epoch, oldHeads, at)
	if err != nil {
		return nil, err
	}
	newState := newDoc.Save()
	now := time.Now().UTC()
	next := copyMeta(meta)
	next.Epoch = newRandomID()
	next.PreviousEpochs = append(next.PreviousEpochs, meta.Epoch)
	next.CompactedAt = now
	next.DiskBaseHeads = formatHeads(newDoc.Heads())
	next.LastPositions, next.Ghosts = nil, nil
	next.TransferMarkers = map[string]string{meta.Epoch: newDoc.Heads()[0].String()}
	if next.AdoptedBy != "" && next.AdoptedEpoch == "" {
		next.AdoptedEpoch = meta.Epoch
	}
	if next.Operations, err = countOperations(newState); err != nil {
		return nil, err
	}
	snapshot, err := json.Marshal(snapshotOf(&authorshipState{runs: state.runs, heads: newDoc.Heads()}, next.Epoch))
	if err != nil {
		return nil, err
	}

	// 4. the archive, on disk before the commit
	archive := &ArchiveMeta{UUID: uuid, Path: meta.Path, Epoch: meta.Epoch, ReplacedBy: next.Epoch, ArchivedAt: now,
		CompactedHeads: formatHeads(oldHeads), Heads: formatHeads(oldHeads), Transferred: true, Operations: meta.Operations,
		TransferMarkers: meta.TransferMarkers}
	if err = s.store.WriteArchive(archive, saved); err != nil {
		return nil, err
	}
	callCompactionHook("archived", uuid)

	// 5. the commit
	s.mu.Lock()
	if s.sessions[meta.Path] != nil {
		err = ErrStateChanged
	} else {
		err = s.store.CommitCompaction(next, newState, generation, snapshot)
	}
	s.mu.Unlock()
	if errors.Is(err, errCommitIncomplete) {
		// committed: the state and the index are the new epoch, only the meta on disk waits
		// for the next start or the next save
		log.Printf("Warning: the compaction of %s is committed, but its meta could not be written: %v", meta.Path, err)
		err = nil
	}
	if err != nil {
		if derr := s.store.DeleteArchive(uuid, meta.Epoch); derr != nil {
			log.Printf("Unable to delete the archive of the compaction of %s that did not commit: %v", meta.Path, derr)
		}
		return nil, err
	}
	log.Printf("Compacted the history of %s: %d operations, now %d (epoch %s, archived %s)", meta.Path, meta.Operations,
		next.Operations, next.Epoch, meta.Epoch)
	return next, nil
}

// newestTime returns the newest timestamp of the changes at heads
func newestTime(doc *automerge.Doc, heads []automerge.ChangeHash) time.Time {
	var newest time.Time
	for _, h := range heads {
		if ch, err := doc.Change(h); err == nil && ch.Timestamp().After(newest) {
			newest = ch.Timestamp()
		}
	}
	if newest.IsZero() {
		newest = time.Now()
	}
	return newest
}

// buildEpoch builds the document of a new epoch from the text and author runs of the old one: a
// server change creates the text, one change per run by the run's actor appends the run's text,
// and an empty change of another server actor is the first transfer marker
func (s *SyncServer) buildEpoch(state *authorshipState, oldEpoch string, oldHeads []automerge.ChangeHash, at time.Time) (*automerge.Doc, error) {
	creator, err := s.actors.NewServerActor(ActorUserServer)
	if err != nil {
		return nil, err
	}
	doc := automerge.New()
	if err = doc.SetActorID(creator); err != nil {
		return nil, err
	}
	if err = doc.Path(ContentKey).Set(automerge.NewText("")); err != nil {
		return nil, err
	}
	opts := automerge.CommitOptions{Time: &at}
	if _, err = doc.Commit("compaction of epoch "+oldEpoch, opts); err != nil {
		return nil, err
	}
	text := doc.Path(ContentKey).Text()
	runes := []rune(state.text)
	pos := 0
	for _, r := range state.runs {
		if r.length == 0 {
			continue
		}
		if err = doc.SetActorID(r.actor); err != nil {
			return nil, fmt.Errorf("the actor %q of a run: %w", r.actor, err)
		}
		if err = text.Insert(pos, string(runes[pos:pos+r.length])); err != nil {
			return nil, err
		}
		if _, err = doc.Commit("text carried over from epoch "+oldEpoch, opts); err != nil {
			return nil, err
		}
		pos += r.length
	}
	if pos != len(runes) {
		return nil, fmt.Errorf("the author runs cover %d of %d code points", pos, len(runes))
	}
	if err = s.commitMarker(doc, oldEpoch, oldHeads, at); err != nil {
		return nil, err
	}
	return doc, nil
}

// commitMarker commits an empty change of a new server actor whose message names the epoch and
// the heads of it whose text the document has now
func (s *SyncServer) commitMarker(doc *automerge.Doc, epoch string, heads []automerge.ChangeHash, at time.Time) error {
	actor, err := s.actors.NewServerActor(ActorUserServer)
	if err != nil {
		return err
	}
	if err = doc.SetActorID(actor); err != nil {
		return err
	}
	_, err = doc.Commit(markerMessage(epoch, heads), automerge.CommitOptions{Time: &at, AllowEmpty: true})
	return err
}

func markerMessage(epoch string, heads []automerge.ChangeHash) string {
	hexHeads := formatHeads(heads)
	slices.Sort(hexHeads)
	return markerPrefix + epoch + " " + strings.Join(hexHeads, ",")
}

// parseMarker returns the heads of a transfer marker of the epoch, ok is false for any other
// message
func parseMarker(message string, epoch string) ([]automerge.ChangeHash, bool) {
	rest, ok := strings.CutPrefix(message, markerPrefix+epoch+" ")
	if !ok {
		return nil, false
	}
	heads, err := parseHeads(strings.Split(rest, ","))
	if err != nil || len(heads) == 0 {
		return nil, false
	}
	return heads, true
}

// findMarker returns the last transfer marker of an epoch in a document and the archive heads it
// names. cached is a hint (the hash the sidecar remembers); the changes after it are searched for
// a newer marker, since the sidecar may be older than the document after a crash. Only changes
// of server actors count: anyone who may write could commit a change with such a message.
func (s *SyncServer) findMarker(doc *automerge.Doc, cached string, epoch string) (automerge.ChangeHash, []automerge.ChangeHash, error) {
	marker := func(ch *automerge.Change) ([]automerge.ChangeHash, bool) {
		if s.actors.Owner(ch.ActorID()) != ActorUserServer {
			return nil, false
		}
		return parseMarker(ch.Message(), epoch)
	}
	var found automerge.ChangeHash
	var heads []automerge.ChangeHash
	var since []automerge.ChangeHash
	if cached != "" {
		if h, err := automerge.NewChangeHash(cached); err == nil {
			if ch, err := doc.Change(h); err == nil {
				if hh, ok := marker(ch); ok {
					found, heads, since = h, hh, []automerge.ChangeHash{h}
				}
			}
		}
	}
	changes, err := doc.Changes(since...)
	if err != nil {
		return found, nil, err
	}
	for _, ch := range changes {
		if hh, ok := marker(ch); ok {
			found, heads = ch.Hash(), hh
		}
	}
	if heads == nil {
		return found, nil, fmt.Errorf("no transfer marker of the epoch %s", epoch)
	}
	return found, heads, nil
}
