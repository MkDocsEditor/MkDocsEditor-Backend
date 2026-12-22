package collab

import (
	"errors"
	"log"
	"slices"
	"time"

	automerge "github.com/automerge/automerge-go"
)

// The markers of the rename worker: server changes that tell links typed before their author's
// copy of the page had the correction from later ones, see docs/offline-resources.md section 8.

const (
	// renameMarkerMessage is the message of a marker that changes no text
	renameMarkerMessage = "renames seen"

	// renameInlineOperations is how many operations since a marker the worker looks through while
	// it holds the lock of the page. For more, a job works on a copy of the document.
	renameInlineOperations = 2000

	// renameRebasedKeep is how long a rebased actor is remembered: as long as rename records live
	renameRebasedKeep = 30 * 24 * time.Hour
)

// ErrRenameChanged is returned when the paths of a rename record changed since a run of the worker
// read it: the run is void, and the page is looked at again
var ErrRenameChanged = errors.New("the rename record changed")

type (
	// RenameMarker is a server change in a page: the first correction of the links to Paths, or an
	// empty change when there was nothing to correct. A client whose copy has the change knows
	// that Paths are not where its item is.
	RenameMarker struct {
		// Change is the hash of the change
		Change string `json:"change"`
		// Paths are the paths of the record (From, Earlier) it stands for
		Paths []string `json:"paths"`
		// Seen: the worker has decided about all characters the actor inserted with an operation
		// below this counter
		Seen uint64 `json:"seen,omitempty"`
		// Known is the counter of the first operation of the actor's first change that builds on
		// Change, 0 as long as there is none
		Known uint64 `json:"known,omitempty"`
		// Op is the operation counter of Change. It ascends from a marker to one made later.
		Op uint64 `json:"op,omitempty"`
		// Inherited is true for the marker of another actor of the same client, see inheritMarkers
		Inherited bool `json:"inherited,omitempty"`
	}

	// PendingRename is the state of a record after a server change that is about to be made. It is
	// stored before the change: after a crash in between, the document tells whether it counts.
	PendingRename struct {
		Change  string         `json:"change"`
		Markers []RenameMarker `json:"markers"`
	}

	// renameLineage says which changes after a marker build on it, up to heads. It is advanced
	// with later changes. Guarded by the lock of the page's session.
	renameLineage struct {
		marker automerge.ChangeHash
		heads  []automerge.ChangeHash
		// maxOp is the largest operation counter seen
		maxOp uint64
		// building are the marker and the changes that build on it
		building map[automerge.ChangeHash]struct{}
		actors   map[string]actorOperations
	}

	// actorOperations are counters of the operations of an actor after a marker: next is the one
	// after its last operation, known the first of its first change that builds on the marker (0:
	// none does)
	actorOperations struct {
		next, known uint64
	}
)

func (m *RenameMarker) finished() bool {
	return m.Known > 0 && m.Seen >= m.Known
}

func cloneMarkers(markers []RenameMarker) []RenameMarker {
	out := slices.Clone(markers)
	for i := range out {
		out[i].Paths = slices.Clone(out[i].Paths)
	}
	return out
}

// Clone returns a copy that shares nothing with r
func (r *RenameRecord) Clone() RenameRecord {
	c := *r
	c.From, c.Earlier, c.Heads = slices.Clone(r.From), slices.Clone(r.Earlier), slices.Clone(r.Heads)
	c.Ranges, c.PagePathHeads = slices.Clone(r.Ranges), slices.Clone(r.PagePathHeads)
	c.Markers = cloneMarkers(r.Markers)
	if r.Pending != nil {
		c.Pending = &PendingRename{Change: r.Pending.Change, Markers: cloneMarkers(r.Pending.Markers)}
	}
	return c
}

// eachMarker calls f for the markers of the record, those of a pending change included
func (r *RenameRecord) eachMarker(f func(m *RenameMarker)) {
	for i := range r.Markers {
		f(&r.Markers[i])
	}
	if r.Pending != nil {
		for i := range r.Pending.Markers {
			f(&r.Pending.Markers[i])
		}
	}
}

// FollowPath notes that a move took a path of the record along: who knows the old one knows it
func (r *RenameRecord) FollowPath(from string, to string) {
	r.eachMarker(func(m *RenameMarker) {
		if slices.Contains(m.Paths, from) && !slices.Contains(m.Paths, to) {
			m.Paths = append(m.Paths, to)
		}
	})
}

// ForgetPath removes a path that is no path of the record any more from its markers
func (r *RenameRecord) ForgetPath(path string) {
	r.eachMarker(func(m *RenameMarker) {
		m.Paths = slices.DeleteFunc(m.Paths, func(p string) bool { return p == path })
	})
}

// ForActor turns the record into that of another actor, whose operations nobody looked at yet
func (r *RenameRecord) ForActor(actor string) {
	r.ActorID = actor
	r.eachMarker(func(m *RenameMarker) { m.Seen, m.Known = 0, 0 })
}

// markerOf returns the marker of a path, nil if it has none yet
func (r *RenameRecord) markerOf(path string) *RenameMarker {
	for i := range r.Markers {
		if slices.Contains(r.Markers[i].Paths, path) {
			return &r.Markers[i]
		}
	}
	return nil
}

// unmarked returns the paths of the record without a marker: the worker never handled them
func (r *RenameRecord) unmarked() []string {
	var out []string
	for _, p := range slices.Concat(r.From, r.Earlier) {
		if r.markerOf(p) == nil && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// Finished reports whether no later change of the actor can have a link to correct: every path has
// a marker, the actor's copy has it, and all the actor typed before is looked at
func (r *RenameRecord) Finished() bool {
	return r.Pending == nil && len(r.unmarked()) == 0 &&
		!slices.ContainsFunc(r.Markers, func(m RenameMarker) bool { return !m.finished() })
}

// inheritMarkers gives a record without markers those of the other actors of its reservation in the
// page (records): a client takes a new actor for a stored copy, and what it types knowing the new
// name of its item stays, whichever of its actors types it. Only markers the document has count.
//
// An actor that carried unsent text into a new epoch is different: all it carried over builds on
// the markers there, whether its author knew them or not. It gets its own marker, in a run that
// looks at all its links. The client registers such an actor only if all of that text is from
// before the item was done. The text can arrive after the record, so an inherited marker is
// dropped then.
//
// It reports whether the record changed.
func (ds *docSession) inheritMarkers(r *RenameRecord, records []RenameRecord) bool {
	if ds.server.renames.isRebased(ds.meta.UUID, r.ActorID) {
		n := len(r.Markers)
		r.Markers = slices.DeleteFunc(r.Markers, func(m RenameMarker) bool { return m.Inherited })
		return len(r.Markers) != n
	}
	if len(r.Heads) > 0 {
		// a record of a server without markers: its own first run knows what was looked at
		return false
	}
	changed := false
	for _, p := range r.unmarked() {
		// the first one: who knows a later one knows it too
		var first *RenameMarker
		for i := range records {
			o := &records[i]
			if o.ReservationID != r.ReservationID || o.ActorID == r.ActorID {
				continue
			}
			if m := o.markerOf(p); m != nil && (first == nil || m.Op < first.Op) && ds.change(m.Change) != nil {
				first = m
			}
		}
		if first == nil {
			continue
		}
		changed = true
		if i := slices.IndexFunc(r.Markers, func(m RenameMarker) bool { return m.Change == first.Change && m.Inherited }); i >= 0 {
			r.Markers[i].Paths = append(r.Markers[i].Paths, p)
			continue
		}
		r.Markers = append(r.Markers, RenameMarker{Change: first.Change, Paths: []string{p}, Op: first.Op, Inherited: true})
	}
	return changed
}

// noteRebasedActors remembers the actors of changes that came over a connection whose client had
// another epoch: they carry its unsent text into this one. A restart forgets them, then their
// links are left alone.
func (q *renameQueue) noteRebasedActors(pageUUID string, actors []string, now time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for k, at := range q.rebased {
		if now.Sub(at) > renameRebasedKeep {
			delete(q.rebased, k)
		}
	}
	for _, a := range actors {
		q.rebased[pageUUID+" "+a] = now
	}
}

func (q *renameQueue) isRebased(pageUUID string, actor string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	_, ok := q.rebased[pageUUID+" "+actor]
	return ok
}

// newRenameLineage starts at a marker that is in the document
func newRenameLineage(marker *automerge.Change) *renameLineage {
	hash := marker.Hash()
	return &renameLineage{
		marker: hash, heads: []automerge.ChangeHash{hash}, maxOp: marker.MaxOp(),
		building: map[automerge.ChangeHash]struct{}{hash: {}}, actors: map[string]actorOperations{},
	}
}

// advance looks at the changes of doc since heads
func (l *renameLineage) advance(doc *automerge.Doc) error {
	heads := doc.Heads()
	if sameHeads(heads, l.heads) {
		return nil
	}
	// in causal order
	changes, err := doc.Changes(l.heads...)
	if err != nil {
		return err
	}
	for _, ch := range changes {
		actor := ch.ActorID()
		ops := l.actors[actor]
		ops.next = ch.MaxOp() + 1
		l.maxOp = max(l.maxOp, ch.MaxOp())
		if slices.ContainsFunc(ch.Dependencies(), func(h automerge.ChangeHash) bool { _, ok := l.building[h]; return ok }) {
			l.building[ch.Hash()] = struct{}{}
			if ops.known == 0 {
				ops.known = ch.StartOp()
			}
		}
		l.actors[actor] = ops
	}
	l.heads = heads
	return nil
}

// change returns a change of the document, nil if it does not have it
func (ds *docSession) change(hash string) *automerge.Change {
	h, err := automerge.NewChangeHash(hash)
	if err != nil {
		log.Printf("Invalid change %q in a rename record of %s: %v", hash, ds.meta.Path, err)
		return nil
	}
	ch, err := ds.doc.Change(h)
	if err != nil {
		// not in the document: the only error for a valid hash
		return nil
	}
	return ch
}

// settleRename decides about a change that was about to be made when the record was stored: if the
// document has it, its markers count, else it never was made. It reports whether there was one.
func (ds *docSession) settleRename(r *RenameRecord) bool {
	if r.Pending == nil {
		return false
	}
	if ds.change(r.Pending.Change) != nil {
		r.Markers = r.Pending.Markers
	}
	r.Pending = nil
	return true
}

// renameLineagesLocked returns the lineages of the markers of the records at the heads of the
// document, by the hash of the marker, and whether they are ready. A marker the document does not
// have (its state was replaced by an older one) has none. If a lot happened since a marker, they
// are not ready, and the job works on it. Caller holds mu.
func (ds *docSession) renameLineagesLocked(records []RenameRecord) (map[string]*renameLineage, *authorshipJob, error) {
	q := &ds.server.renames
	known := q.lineagesOf(ds.meta.UUID)
	out := map[string]*renameLineage{}
	var newest uint64
	for _, h := range ds.doc.Heads() {
		ch, err := ds.doc.Change(h)
		if err != nil {
			return nil, nil, err
		}
		newest = max(newest, ch.MaxOp())
	}
	var behind []*renameLineage
	for i := range records {
		for _, m := range records[i].Markers {
			if m.finished() || out[m.Change] != nil {
				continue
			}
			l := known[m.Change]
			if l == nil {
				ch := ds.change(m.Change)
				if ch == nil {
					continue
				}
				l = newRenameLineage(ch)
			}
			out[m.Change] = l
			if newest > l.maxOp+renameInlineOperations {
				behind = append(behind, l)
			}
		}
	}
	if len(behind) > 0 {
		return nil, ds.startLineageJobLocked(behind), nil
	}
	for _, l := range out {
		if err := l.advance(ds.doc); err != nil {
			q.dropLineages(ds.meta.UUID)
			return nil, nil, err
		}
	}
	// only what is still needed stays in memory
	q.setLineages(ds.meta.UUID, out)
	return out, nil, nil
}

// startLineageJobLocked advances lineages on a copy of the document, without a lock. The result is
// kept for the next run of the worker, also when the page is unloaded meanwhile. It returns nil
// when the server is shutting down. Caller holds mu.
func (ds *docSession) startLineageJobLocked(behind []*renameLineage) *authorshipJob {
	s := ds.server
	s.authorshipMu.Lock()
	defer s.authorshipMu.Unlock()
	if s.authorshipStopped {
		return nil
	}
	job := &authorshipJob{done: make(chan struct{})}
	s.authorshipWorkers.Add(1)
	saved, uuid := ds.doc.Save(), ds.meta.UUID
	markers := make([]automerge.ChangeHash, 0, len(behind))
	for _, l := range behind {
		markers = append(markers, l.marker)
	}
	go func() {
		defer s.authorshipWorkers.Done()
		defer close(job.done)
		select {
		case s.authorshipSlots <- struct{}{}:
			defer func() { <-s.authorshipSlots }()
		case <-s.stop:
			job.err = errAuthorshipStopped
			return
		}
		done, err := computeLineages(saved, markers)
		if err != nil {
			job.err = err
			return
		}
		for hash, l := range done {
			s.renames.addLineage(uuid, hash, l)
		}
	}()
	return job
}

// computeLineages builds the lineages of markers of a saved document from the start
func computeLineages(saved []byte, markers []automerge.ChangeHash) (map[string]*renameLineage, error) {
	doc, err := automerge.Load(saved)
	if err != nil {
		return nil, err
	}
	out := map[string]*renameLineage{}
	for _, hash := range markers {
		ch, err := doc.Change(hash)
		if err != nil {
			return nil, err
		}
		l := newRenameLineage(ch)
		if err = l.advance(doc); err != nil {
			return nil, err
		}
		out[hash.String()] = l
	}
	return out, nil
}

// lineagesOf returns the lineages kept for a page, by the hash of the marker
func (q *renameQueue) lineagesOf(pageUUID string) map[string]*renameLineage {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.lineages[pageUUID]
}

// setLineages replaces the lineages kept for a page
func (q *renameQueue) setLineages(pageUUID string, lineages map[string]*renameLineage) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(lineages) == 0 {
		delete(q.lineages, pageUUID)
		return
	}
	q.lineages[pageUUID] = lineages
}

func (q *renameQueue) dropLineages(pageUUID string) {
	q.setLineages(pageUUID, nil)
}

// addLineage keeps the result of a job. The maps are replaced, never changed: a run may read one.
func (q *renameQueue) addLineage(pageUUID string, hash string, l *renameLineage) {
	q.mu.Lock()
	defer q.mu.Unlock()
	next := map[string]*renameLineage{hash: l}
	for h, old := range q.lineages[pageUUID] {
		if h != hash {
			next[h] = old
		}
	}
	q.lineages[pageUUID] = next
}

// isRenameMarker reports whether a change is a marker without a text change
func (s *SyncServer) isRenameMarker(ch *automerge.Change) bool {
	return ch.Message() == renameMarkerMessage && ch.MaxOp() < ch.StartOp() && s.actors.Owner(ch.ActorID()) == ActorUserServer
}

// onlyRenameMarkersSince reports whether the document changed since a revision by markers alone,
// which are no change to anybody. Caller holds mu.
func (ds *docSession) onlyRenameMarkersSince(revision string) bool {
	heads, err := ParseRevision(revision)
	if err != nil {
		return false
	}
	for _, h := range heads {
		// a revision of another epoch
		if _, err = ds.doc.Change(h); err != nil {
			return false
		}
	}
	changes, err := ds.doc.Changes(heads...)
	if err != nil {
		log.Printf("Unable to read the changes of %s since %s: %v", ds.meta.Path, revision, err)
		return false
	}
	return !slices.ContainsFunc(changes, func(ch *automerge.Change) bool { return !ds.server.isRenameMarker(ch) })
}
