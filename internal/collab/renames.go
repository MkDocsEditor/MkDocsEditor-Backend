package collab

import (
	"errors"
	"log"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/metrics"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/references"
	automerge "github.com/automerge/automerge-go"
	"github.com/sergi/go-diff/diffmatchpatch"
)

// The rename worker rewrites a client's links to a file that the server put at another path
// than the client asked for, see docs/offline-resources.md section 8.

const (
	// DefaultRenameDelay is how long the worker waits after a page was scheduled, so a burst of
	// sync messages of the same actor leads to one run
	DefaultRenameDelay = time.Second
	// renameRetryDelay is the first wait before the worker tries a page again that failed (no
	// authorship, the page could not be loaded); it doubles up to renameMaxRetryDelay
	renameRetryDelay    = 5 * time.Second
	renameMaxRetryDelay = 30 * time.Minute
	// renameMaxWaits is how many jobs in a row a run waits for without a pause: one for the history
	// and one for the authorship, and another because the page changed meanwhile. More mean that
	// the result of a job is lost, like an authorship snapshot that cannot be written.
	renameMaxWaits = 3
)

type (
	// RenameRecord says that the links of one actor in one page to the paths From mean the
	// file now at Final
	RenameRecord struct {
		PageUUID      string
		ReservationID string
		ActorID       string
		// PagePath is the path of the page as the client knew it when it registered: its
		// relative links are written from there
		PagePath string
		// PageMoved is true when the page moved after the registration; PagePathHeads are the
		// heads of the page at the move. Links inserted later are read from the page's current
		// path only.
		PageMoved     bool
		PagePathHeads []string
		// From are the paths the client asked for: the requested path and where moves took it.
		// The late fix leaves links to them alone in this page.
		From []string
		// Earlier are final paths the worker may have written before a rename at completion or
		// a folder move changed Final
		Earlier []string
		Final   string
		// Heads are the heads of the page after the last run, nil before the first one. For paths
		// without a marker, later runs only look at links inserted after them.
		Heads []string
		// Ranges are the byte ranges of the destinations the last run rewrote, in the text at
		// Heads
		Ranges []TextRange
		// Markers say for each path since when the actor knows that its item is elsewhere. A path
		// without one was never handled.
		Markers []RenameMarker
		// Pending is a server change that may not be in the document yet, nil for none
		Pending *PendingRename
	}

	// TextRange is a byte range of a text
	TextRange struct {
		Start int `json:"start"`
		End   int `json:"end"`
	}

	// renameQueue holds the pages the worker has to look at and when
	renameQueue struct {
		mu sync.Mutex
		// delay is the wait after ScheduleRenames
		delay time.Duration
		due   map[string]time.Time
		// failures counts the failed runs of a page in a row, for the backoff
		failures map[string]int
		// waiting are the pages whose authorship job a goroutine waits for
		waiting map[string]bool
		// lineages are kept between the runs for pages whose actors do not know all renames yet,
		// by page and marker. The inner maps are never changed.
		lineages map[string]map[string]*renameLineage
		// waits counts the jobs a page waited for since its last run that ended
		waits map[string]int
		// rebased are the actors that carried unsent text into a new epoch, with the time, see
		// noteRebasedActors
		rebased map[string]time.Time
		wake    chan struct{}
	}

	// renameOutcome is how a run of the worker on a page ended
	renameOutcome int
)

const (
	// renameDone: the records are applied (or there was nothing to do)
	renameDone renameOutcome = iota
	// renameWait: the authorship needs a job; the page runs again when it is done
	renameWait
	// renameFailed: the page runs again after the backoff
	renameFailed
)

func newRenameQueue() renameQueue {
	return renameQueue{delay: DefaultRenameDelay, due: map[string]time.Time{}, failures: map[string]int{},
		waiting: map[string]bool{}, lineages: map[string]map[string]*renameLineage{},
		waits: map[string]int{}, rebased: map[string]time.Time{}, wake: make(chan struct{}, 1)}
}

// SetRenameDelay sets the wait between scheduling a page and the run of the worker
func (s *SyncServer) SetRenameDelay(d time.Duration) {
	s.renames.mu.Lock()
	defer s.renames.mu.Unlock()
	s.renames.delay = d
}

// ScheduleRenames asks the rename worker to apply the rename records of a page (by the uuid of
// its state). It never blocks.
func (s *SyncServer) ScheduleRenames(pageUUID string) {
	s.renames.mu.Lock()
	at := time.Now().Add(s.renames.delay)
	s.renames.mu.Unlock()
	s.scheduleRenamesAt(pageUUID, at)
}

// scheduleRenamesAt asks the worker to look at a page at the given time, or earlier if it was
// due earlier already
func (s *SyncServer) scheduleRenamesAt(pageUUID string, at time.Time) {
	if pageUUID == "" {
		return
	}
	s.renames.mu.Lock()
	if cur, ok := s.renames.due[pageUUID]; !ok || at.Before(cur) {
		s.renames.due[pageUUID] = at
	}
	s.renames.mu.Unlock()
	select {
	case s.renames.wake <- struct{}{}:
	default:
	}
}

// renameFailed schedules a page again after the backoff: 5 s, doubled after every failure in a
// row, at most 30 minutes. The records end after 30 days at most, and so do the tries.
func (s *SyncServer) renameFailed(pageUUID string) {
	s.renames.mu.Lock()
	n := s.renames.failures[pageUUID]
	s.renames.failures[pageUUID] = n + 1
	s.renames.mu.Unlock()
	delay := renameMaxRetryDelay
	if n < 20 {
		delay = min(renameRetryDelay<<n, renameMaxRetryDelay)
	}
	s.scheduleRenamesAt(pageUUID, time.Now().Add(delay))
}

// renameSucceeded resets the backoff of a page
func (s *SyncServer) renameSucceeded(pageUUID string) {
	s.renames.mu.Lock()
	delete(s.renames.failures, pageUUID)
	delete(s.renames.waits, pageUUID)
	s.renames.mu.Unlock()
}

// renameWorker applies rename records, one page at a time, when they are due
func (s *SyncServer) renameWorker() {
	defer close(s.renamesDone)
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	for {
		now := time.Now()
		var ready []string
		var next time.Time
		s.renames.mu.Lock()
		for p, at := range s.renames.due {
			if !at.After(now) {
				ready = append(ready, p)
				delete(s.renames.due, p)
			} else if next.IsZero() || at.Before(next) {
				next = at
			}
		}
		s.renames.mu.Unlock()
		if len(ready) == 0 {
			var tick <-chan time.Time
			if !next.IsZero() {
				timer.Reset(time.Until(next))
				tick = timer.C
			}
			select {
			case <-s.stop:
				timer.Stop()
				return
			case <-s.renames.wake:
			case <-tick:
			}
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			continue
		}
		sort.Strings(ready)
		for _, p := range ready {
			select {
			case <-s.stop:
				return
			default:
			}
			s.applyRenames(p)
		}
	}
}

// applyRenames applies the rename records of a page. The records are read before the session
// lock is taken: the reservations mutex comes after it. It never waits for an authorship job:
// a goroutine does, and schedules the page again.
func (s *SyncServer) applyRenames(pageUUID string) {
	if s.reservations == nil {
		return
	}
	records := s.reservations.RenameRecords(pageUUID)
	if !slices.ContainsFunc(records, func(r RenameRecord) bool { return !r.Finished() }) {
		s.renames.dropLineages(pageUUID)
		s.renameSucceeded(pageUUID)
		return
	}
	s.renames.mu.Lock()
	waiting := s.renames.waiting[pageUUID]
	s.renames.mu.Unlock()
	if waiting {
		// the page runs again when the job is done
		return
	}
	outcome, job := s.runRenames(pageUUID, records)
	switch outcome {
	case renameDone:
		s.renameSucceeded(pageUUID)
	case renameFailed:
		s.renameFailed(pageUUID)
	case renameWait:
		s.waitForAuthorship(pageUUID, job)
	}
}

// waitForAuthorship schedules the page again when the job on its authorship or its history is
// done, or after the backoff when the job failed or was one of too many in a row
func (s *SyncServer) waitForAuthorship(pageUUID string, job *authorshipJob) {
	s.renames.mu.Lock()
	if s.renames.waiting[pageUUID] {
		s.renames.mu.Unlock()
		return
	}
	s.renames.waiting[pageUUID] = true
	s.renames.waits[pageUUID]++
	tooMany := s.renames.waits[pageUUID] > renameMaxWaits
	s.renames.mu.Unlock()
	go func() {
		select {
		case <-job.done:
		case <-s.stop:
			return
		}
		// before the page is due again: the worker leaves a waiting page alone, and would take it
		// off the queue for nothing
		s.renames.mu.Lock()
		delete(s.renames.waiting, pageUUID)
		s.renames.mu.Unlock()
		if job.err != nil {
			log.Printf("No authorship or history of page %s for the links to renamed uploads, trying again later: %v", pageUUID, job.err)
			s.renameFailed(pageUUID)
			return
		}
		if tooMany {
			log.Printf("The authorship or history of page %s is not at hand after its job, trying the links to renamed uploads again later", pageUUID)
			s.renameFailed(pageUUID)
			return
		}
		s.scheduleRenamesAt(pageUUID, time.Now())
	}()
}

// runRenames runs applyRenamesLocked on the session of a page. A loaded session is locked
// without the lock of the sync server, so sessions open and close meanwhile; a page nobody has
// open is loaded for the run.
func (s *SyncServer) runRenames(pageUUID string, records []RenameRecord) (renameOutcome, *authorshipJob) {
	meta := s.store.ByUUID(pageUUID)
	if meta == nil {
		// deleted: the records stay without effect until they end
		return renameDone, nil
	}
	d := s.treeManager.DocumentAt(meta.Path)
	if d == nil {
		log.Printf("The page %s with links to renamed uploads is not in the tree, trying again later", meta.Path)
		return renameFailed, nil
	}
	rel, err := s.relPath(d.Path)
	if err != nil {
		log.Printf("Unable to rewrite the links of %s to renamed uploads: %v", meta.Path, err)
		return renameFailed, nil
	}
	s.mu.Lock()
	ds := s.sessions[rel]
	s.mu.Unlock()
	if ds != nil {
		ds.mu.Lock()
		if !ds.closed && ds.meta.UUID == pageUUID {
			outcome, job := ds.applyRenamesLocked(records)
			ds.mu.Unlock()
			return outcome, job
		}
		ds.mu.Unlock()
	}
	outcome, job := renameFailed, (*authorshipJob)(nil)
	err = s.withSession(d, func(ds *docSession) error {
		if ds.meta.UUID == pageUUID {
			outcome, job = ds.applyRenamesLocked(records)
		}
		// else another lineage is at the path: the page moved meanwhile, it is found again
		return nil
	})
	if err != nil {
		log.Printf("Unable to rewrite the links of %s to renamed uploads, trying again later: %v", meta.Path, err)
		return renameFailed, nil
	}
	return outcome, job
}

// renameMatch is a link that a record covers
type renameMatch struct {
	edit   references.TextEdit
	record int
}

// applyRenamesLocked rewrites the links that the records cover, as one server change, and
// stores the result in the records. The first change for a path of a record is its marker: later
// only links that were typed without knowing it are rewritten, see RenameMarker. When the
// authorship or the history is not at hand it returns the job to wait for and changes nothing:
// links are never rewritten without them. Caller holds mu.
func (ds *docSession) applyRenamesLocked(records []RenameRecord) (renameOutcome, *authorshipJob) {
	if ds.closed {
		return renameFailed, nil
	}
	formatted := formatHeads(ds.doc.Heads())
	var due []RenameRecord
	settled := false
	changed := make([]bool, len(records))
	for i := range records {
		changed[i] = ds.settleRename(&records[i])
		settled = settled || changed[i]
	}
	for i := range records {
		if ds.inheritMarkers(&records[i], records) {
			changed[i] = true
		}
	}
	for i, r := range records {
		if changed[i] || len(r.unmarked()) > 0 || !r.Finished() && !sameStringSet(r.Heads, formatted) {
			due = append(due, r)
		}
	}
	if len(due) == 0 {
		return renameDone, nil
	}
	fail := func(what string, err error) (renameOutcome, *authorshipJob) {
		log.Printf("Unable to %s of %s for the links to renamed uploads, trying again later: %v", what, ds.meta.Path, err)
		return renameFailed, nil
	}
	// a nil job means that the server is shutting down
	wait := func(job *authorshipJob) (renameOutcome, *authorshipJob) {
		if job == nil {
			return renameFailed, nil
		}
		return renameWait, job
	}
	lineages, job, err := ds.renameLineagesLocked(due)
	if err != nil {
		return fail("read the history", err)
	}
	if lineages == nil {
		return wait(job)
	}
	text, err := ds.text()
	if err != nil {
		return fail("read the text", err)
	}
	authorship, job := ds.authorshipOrJobLocked()
	if authorship == nil {
		return wait(job)
	}
	if !sameStringSet(authorship.Heads, formatted) {
		log.Printf("The authorship of %s is not at its heads, trying the links to renamed uploads again later", ds.meta.Path)
		return renameFailed, nil
	}
	matches, err := ds.findRenameMatches(text, due, lineages, actorsByRune(authorship.Runs, utf8.RuneCountInString(text)))
	if err != nil {
		return fail("read the characters", err)
	}

	before := make([]RenameRecord, len(due))
	unmarked := false
	for i := range due {
		before[i] = due[i].Clone()
		unmarked = unmarked || len(due[i].unmarked()) > 0
		due[i].Heads, due[i].Ranges = formatted, nil
		for j := range due[i].Markers {
			m := &due[i].Markers[j]
			if l := lineages[m.Change]; l != nil {
				ops := l.actors[due[i].ActorID]
				m.Seen, m.Known = max(m.Seen, ops.next), ops.known
			}
		}
	}
	// what a record says about the document must not be ahead of the document on the disk: after a
	// crash the clients send what is missing again, and it would count as seen. The change below is
	// saved together with all before it.
	last := len(matches) == 0 && !unmarked
	if settled || ds.dirty && last {
		if err = ds.saveDocLocked(ds.doc); err != nil {
			return fail("save the state", err)
		}
	}
	if last {
		return ds.storeRenamesLocked(due), nil
	}

	fork, change, err := ds.renameChangeLocked(text, matches, due)
	if err != nil {
		return fail("rewrite the text", err)
	}
	// First the records say which change is coming, then the page is saved with it, and only then
	// the document gets it and the clients see it. Whatever a crash cuts off, the next run knows whether the
	// change was made, and never repeats one that somebody may have reverted.
	for i := range due {
		before[i].Pending = &PendingRename{Change: change, Markers: cloneMarkers(due[i].Markers)}
	}
	if outcome, ok := ds.tryStoreRenamesLocked(before); !ok {
		return outcome, nil
	}
	// saved before the document has it: what could not be saved must not reach a client, which
	// would bring it back after a crash, when the next run has made the change again
	if err = ds.saveDocLocked(fork); err != nil {
		return fail("save the state", err)
	}
	if _, err = ds.doc.Merge(fork); err != nil {
		return fail("merge the new text", err)
	}
	// at least one, so the next authorship snapshot has the change
	ds.authorshipPending++
	formatted = formatHeads(ds.doc.Heads())
	for i := range due {
		due[i].Heads = formatted
	}
	if len(matches) > 0 {
		delta := 0
		for _, m := range matches {
			start := m.edit.Start + delta
			due[m.record].Ranges = append(due[m.record].Ranges, TextRange{Start: start, End: start + len(m.edit.Replacement)})
			delta += len(m.edit.Replacement) - (m.edit.End - m.edit.Start)
		}
		log.Printf("Rewrote %d links to renamed uploads in %s", len(matches), ds.meta.Path)
		metrics.ReservationLinkRewrites.Add(float64(len(matches)))
		ds.meta.LastChange = time.Now().UTC()
		ds.scheduleFlushLocked()
	}
	ds.broadcastSyncLocked()
	return ds.storeRenamesLocked(due), nil
}

// renameChangeLocked makes the server change of a run in a fork: the edits, or an empty change if
// there are none. It becomes the marker of the paths that have none yet. Nobody hears of the actor
// of an empty change: it wrote nothing. Caller holds mu.
func (ds *docSession) renameChangeLocked(text string, matches []renameMatch, due []RenameRecord) (*automerge.Doc, string, error) {
	fork, err := ds.doc.Fork()
	if err != nil {
		return nil, "", err
	}
	seen := map[string]uint64{}
	for i := range due {
		actor := due[i].ActorID
		if _, ok := seen[actor]; ok || len(due[i].unmarked()) == 0 {
			continue
		}
		if err = fork.SetActorID(actor); err != nil {
			return nil, "", err
		}
		last, err := fork.LastLocalChange()
		if err != nil {
			return nil, "", err
		}
		seen[actor] = 0
		if last != nil {
			seen[actor] = last.MaxOp() + 1
		}
	}
	actor, err := ds.server.actors.NewServerActor(ActorUserServer)
	if err != nil {
		return nil, "", err
	}
	if err = fork.SetActorID(actor); err != nil {
		return nil, "", err
	}
	message := renameMarkerMessage
	if len(matches) > 0 {
		ds.announceActorLocked(actor, ActorUserServer, nil)
		message = "update links to uploads the server renamed"
		edits := make([]references.TextEdit, len(matches))
		for i, m := range matches {
			edits[i] = m.edit
		}
		if err = references.SpliceEdits(fork.Path(ContentKey).Text(), text, edits); err != nil {
			return nil, "", err
		}
	}
	hash, err := fork.Commit(message, automerge.CommitOptions{AllowEmpty: true})
	if err != nil {
		return nil, "", err
	}
	made, err := fork.Change(hash)
	if err != nil {
		return nil, "", err
	}
	for i := range due {
		if paths := due[i].unmarked(); len(paths) > 0 {
			due[i].Markers = append(due[i].Markers, RenameMarker{Change: hash.String(), Paths: paths, Seen: seen[due[i].ActorID], Op: made.StartOp()})
		}
	}
	return fork, hash.String(), nil
}

// saveDocLocked saves doc, the document or a fork that is about to be merged into it, as the state
// of the page. It does not write the file or count an edit: that is left to the flush. Caller
// holds mu.
func (ds *docSession) saveDocLocked(doc *automerge.Doc) error {
	state := doc.Save()
	ds.noteOperationsLocked(state)
	return ds.server.store.Save(ds.meta, state)
}

// storeRenamesLocked stores the records at the end of a run. Caller holds mu.
func (ds *docSession) storeRenamesLocked(records []RenameRecord) renameOutcome {
	outcome, _ := ds.tryStoreRenamesLocked(records)
	return outcome
}

// tryStoreRenamesLocked stores records and reports whether that worked, and how the run ends if
// not. Caller holds mu.
func (ds *docSession) tryStoreRenamesLocked(records []RenameRecord) (renameOutcome, bool) {
	err := ds.server.reservations.StoreRenames(records)
	switch {
	case err == nil:
		return renameDone, true
	case errors.Is(err, ErrRenameChanged):
		// a move or another registration came in between
		ds.server.ScheduleRenames(ds.meta.UUID)
		return renameDone, false
	}
	log.Printf("Unable to store the rename records of %s, trying again later: %v", ds.meta.Path, err)
	return renameFailed, false
}

// findRenameMatches finds the links of the text that the records cover, sorted by position
func (ds *docSession) findRenameMatches(text string, due []RenameRecord, lineages map[string]*renameLineage, runeActors []string) ([]renameMatch, error) {
	s := ds.server
	insertedSince := map[string][]bool{}
	// newSince reports whether the range has characters inserted after heads, unknown when it
	// cannot tell
	newSince := func(heads []string, start int, end int, unknown bool) bool {
		key := strings.Join(heads, ",")
		mask, ok := insertedSince[key]
		if !ok {
			mask = ds.insertedSince(heads, text)
			insertedSince[key] = mask
		}
		if mask == nil {
			return unknown
		}
		return anyTrue(mask, start, end)
	}
	var lookup *references.TreeLookup
	exists := func(p string) bool {
		if lookup == nil {
			lookup = references.NewTreeLookup(s.treeManager.Root())
		}
		return lookup.Resolve(p) != nil || s.isReserved(p)
	}

	var matches []renameMatch
	runeOffset, byteOffset := 0, 0
	runeAt := func(b int) int {
		// refs are sorted by position, so this walks the text once
		if b < byteOffset {
			runeOffset, byteOffset = 0, 0
		}
		runeOffset += utf8.RuneCountInString(text[byteOffset:b])
		byteOffset = b
		return runeOffset
	}
	for _, ref := range references.ParseReferences(text) {
		start, end := runeAt(ref.Start), runeAt(ref.End)
		raw := ref.DestinationText()
		for i, r := range due {
			if !s.writtenBy(runeActors, start, end, r.ActorID) {
				continue
			}
			fromOldPath := func() bool {
				// the path the client knew holds only for links from before the move
				return !r.PageMoved || len(r.PagePathHeads) > 0 && !newSince(r.PagePathHeads, start, end, true)
			}
			serverWritten := func() bool { return s.serverWrote(runeActors, start, end) }
			d, ok := ds.destinationFor(raw, r, exists, fromOldPath, serverWritten)
			if !ok {
				continue
			}
			if m := r.markerOf(d.Path); m == nil {
				// a run of a server without markers may have looked at it
				if len(r.Heads) > 0 && !newSince(r.Heads, start, end, false) {
					continue
				}
			} else if late, err := ds.typedUnknowing(m, lineages[m.Change], r.ActorID, start, end); err != nil {
				return nil, err
			} else if !late {
				continue
			}
			replacement := ref.EscapeReplacement(references.RewriteDestination(d, ds.meta.Path, r.Final))
			if replacement == text[ref.Start:ref.End] {
				break
			}
			matches = append(matches, renameMatch{edit: references.TextEdit{Start: ref.Start, End: ref.End, Replacement: replacement, Line: ref.Line}, record: i})
			break
		}
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i].edit.Start < matches[j].edit.Start })
	return matches, nil
}

// typedUnknowing reports whether the actor typed the destination [start, end) without knowing the
// marker, and no run has decided about it yet: at least one of its characters came after what the
// marker has seen, and none with a change that builds on the marker. A destination the actor
// brought back by deleting characters, like those of a correction, has none that came later.
func (ds *docSession) typedUnknowing(m *RenameMarker, l *renameLineage, actor string, start int, end int) (bool, error) {
	if m.finished() || l == nil {
		return false, nil
	}
	ops, err := ds.doc.Path(ContentKey).Text().InsertedBy(start, end)
	if err != nil {
		return false, err
	}
	known, late := l.actors[actor].known, false
	for _, op := range ops {
		if op.ActorID != actor {
			continue
		}
		if known > 0 && op.Counter >= known {
			return false, nil
		}
		late = late || op.Counter >= m.Seen
	}
	return late, nil
}

// destinationFor parses a destination as the client may have written it: from the page's
// current path, or from the path the page had for the client. The second only for a link from
// before a move of the page (fromOldPath) that does not mean an item that is there from the
// current path. ok is true when it points to one of the record's paths. An earlier final path is
// free for others again: when an item is there now, a link counts only if the server wrote in it
// (serverWritten), else the actor may mean that item.
func (ds *docSession) destinationFor(raw string, r RenameRecord, exists func(string) bool, fromOldPath func() bool,
	serverWritten func() bool) (references.Destination, bool) {
	covered := func(p string) bool {
		return slices.Contains(r.From, p) || slices.Contains(r.Earlier, p) && (!exists(p) || serverWritten())
	}
	d, ok := references.ParseDestination(ds.meta.Path, raw)
	if ok && !d.Outside && covered(d.Path) {
		return d, true
	}
	if r.PagePath == "" || r.PagePath == ds.meta.Path || ok && !d.Outside && exists(d.Path) || !fromOldPath() {
		return references.Destination{}, false
	}
	old, ok := references.ParseDestination(r.PagePath, raw)
	if ok && !old.Outside && covered(old.Path) {
		return old, true
	}
	return references.Destination{}, false
}

// insertedSince marks the code points of text that changes after heads inserted, by a diff
// with the text at heads (as the authorship does). nil means it cannot tell.
func (ds *docSession) insertedSince(heads []string, text string) []bool {
	parsed, err := parseHeads(heads)
	if err != nil {
		return nil
	}
	old, err := TextAt(ds.doc, parsed)
	if err != nil {
		return nil
	}
	mask := make([]bool, 0, utf8.RuneCountInString(text))
	for _, d := range dmp.DiffMain(old, text, false) {
		n := utf8.RuneCountInString(d.Text)
		switch d.Type {
		case diffmatchpatch.DiffEqual:
			mask = append(mask, make([]bool, n)...)
		case diffmatchpatch.DiffInsert:
			for range n {
				mask = append(mask, true)
			}
		}
	}
	return mask
}

// writtenBy reports whether the destination [start, end) is the actor's: at least one code point
// inserted by the actor, and every other one by the actor or by an actor of the server's pseudo
// user (a server rewrite in between, like a folder move or an earlier run). Text the server
// imported from the file, or that someone replaced over the API, is written by server actors
// too, so a link without any code point of the actor is never the actor's.
func (s *SyncServer) writtenBy(runeActors []string, start int, end int, actor string) bool {
	if start >= end || end > len(runeActors) {
		return false
	}
	own := false
	for _, a := range runeActors[start:end] {
		switch {
		case a == actor:
			own = true
		case s.actors.Owner(a) != ActorUserServer:
			return false
		}
	}
	return own
}

// serverWrote reports whether a server actor inserted a code point of the destination [start, end)
func (s *SyncServer) serverWrote(runeActors []string, start int, end int) bool {
	return slices.ContainsFunc(runeActors[max(start, 0):min(end, len(runeActors))],
		func(a string) bool { return s.actors.Owner(a) == ActorUserServer })
}

// actorsByRune expands authorship runs to the actor of every code point
func actorsByRune(runs []AuthorshipRun, n int) []string {
	out := make([]string, n)
	for _, r := range runs {
		for i := max(r.Start, 0); i < min(r.End, n); i++ {
			out[i] = r.ActorID
		}
	}
	return out
}

func anyTrue(mask []bool, start int, end int) bool {
	for i := max(start, 0); i < min(end, len(mask)); i++ {
		if mask[i] {
			return true
		}
	}
	return false
}

func sameStringSet(a []string, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	x, y := slices.Clone(a), slices.Clone(b)
	sort.Strings(x)
	sort.Strings(y)
	return slices.Equal(x, y)
}

// applyServerEditsLocked merges text edits into the document as a change of a new server actor.
// Caller holds mu.
func (ds *docSession) applyServerEditsLocked(text string, edits []references.TextEdit, message string) error {
	fork, err := ds.forkForServerChangeLocked(ActorUserServer)
	if err != nil {
		return err
	}
	if err = references.SpliceEdits(fork.Path(ContentKey).Text(), text, edits); err != nil {
		return err
	}
	if _, err = fork.Commit(message); err != nil {
		return err
	}
	_, err = ds.doc.Merge(fork)
	return err
}

// actorsOf returns the actors of changes, each once
func actorsOf(changes []*automerge.Change) []string {
	actors := make([]string, 0, 1)
	for _, ch := range changes {
		if a := ch.ActorID(); !slices.Contains(actors, a) {
			actors = append(actors, a)
		}
	}
	return actors
}

// renameActorsChangedLocked schedules the rename worker when changes of an actor with a rename
// record reached the page. Caller holds mu.
func (ds *docSession) renameActorsChangedLocked(changes []*automerge.Change) {
	s := ds.server
	if s.reservations == nil || len(changes) == 0 {
		return
	}
	actors := actorsOf(changes)
	if s.reservations.HasRenameActor(ds.meta.UUID, actors) {
		s.ScheduleRenames(ds.meta.UUID)
	}
}

// scheduleAllRenames schedules every page with active rename records, at startup: a link that
// arrived before a restart and was not rewritten yet is not lost
func (s *SyncServer) scheduleAllRenames() {
	for _, p := range s.reservations.RenamePages() {
		s.ScheduleRenames(p)
	}
}
