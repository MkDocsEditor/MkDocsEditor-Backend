package collab

import (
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
		// Heads are the heads of the page after the last run, nil before the first one. Later
		// runs only look at links inserted after them.
		Heads []string
		// Ranges are the byte ranges of the destinations the last run rewrote, in the text at
		// Heads
		Ranges []TextRange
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
		waiting: map[string]bool{}, wake: make(chan struct{}, 1)}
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
	if len(records) == 0 {
		s.renameSucceeded(pageUUID)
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

// waitForAuthorship schedules the page again when its authorship job is done, or after the
// backoff when the job failed
func (s *SyncServer) waitForAuthorship(pageUUID string, job *authorshipJob) {
	s.renames.mu.Lock()
	if s.renames.waiting[pageUUID] {
		s.renames.mu.Unlock()
		return
	}
	s.renames.waiting[pageUUID] = true
	s.renames.mu.Unlock()
	go func() {
		defer func() {
			s.renames.mu.Lock()
			delete(s.renames.waiting, pageUUID)
			s.renames.mu.Unlock()
		}()
		select {
		case <-job.done:
		case <-s.stop:
			return
		}
		if job.err != nil {
			log.Printf("No authorship of page %s for the links to renamed uploads, trying again later: %v", pageUUID, job.err)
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
// stores the result in the records. When the authorship is not at hand it returns the job to
// wait for and changes nothing: links are never rewritten without it. Caller holds mu.
func (ds *docSession) applyRenamesLocked(records []RenameRecord) (renameOutcome, *authorshipJob) {
	if ds.closed {
		return renameFailed, nil
	}
	formatted := formatHeads(ds.doc.Heads())
	var due []RenameRecord
	for _, r := range records {
		if !sameStringSet(r.Heads, formatted) {
			due = append(due, r)
		}
	}
	if len(due) == 0 {
		return renameDone, nil
	}
	text, err := ds.text()
	if err != nil {
		log.Printf("Unable to read %s for the links to renamed uploads, trying again later: %v", ds.meta.Path, err)
		return renameFailed, nil
	}
	authorship, job := ds.authorshipOrJobLocked()
	if authorship == nil {
		if job == nil {
			// shutting down
			return renameFailed, nil
		}
		return renameWait, job
	}
	if !sameStringSet(authorship.Heads, formatted) {
		log.Printf("The authorship of %s is not at its heads, trying the links to renamed uploads again later", ds.meta.Path)
		return renameFailed, nil
	}
	matches := ds.findRenameMatches(text, due, actorsByRune(authorship.Runs, utf8.RuneCountInString(text)))
	ranges := make([][]TextRange, len(due))
	if len(matches) > 0 {
		edits := make([]references.TextEdit, len(matches))
		for i, m := range matches {
			edits[i] = m.edit
		}
		if err = ds.applyServerEditsLocked(text, edits, "update links to uploads the server renamed"); err != nil {
			log.Printf("Unable to rewrite the links of %s to renamed uploads, trying again later: %v", ds.meta.Path, err)
			return renameFailed, nil
		}
		delta := 0
		for _, m := range matches {
			start := m.edit.Start + delta
			ranges[m.record] = append(ranges[m.record], TextRange{Start: start, End: start + len(m.edit.Replacement)})
			delta += len(m.edit.Replacement) - (m.edit.End - m.edit.Start)
		}
		log.Printf("Rewrote %d links to renamed uploads in %s", len(matches), ds.meta.Path)
		metrics.ReservationLinkRewrites.Add(float64(len(matches)))
		ds.meta.LastChange = time.Now().UTC()
		ds.scheduleFlushLocked()
		ds.broadcastSyncLocked()
		formatted = formatHeads(ds.doc.Heads())
	}
	for i, r := range due {
		r.Heads, r.Ranges = formatted, ranges[i]
		ds.server.reservations.StoreRename(r)
	}
	return renameDone, nil
}

// findRenameMatches finds the links of the text that the records cover, sorted by position
func (ds *docSession) findRenameMatches(text string, due []RenameRecord, runeActors []string) []renameMatch {
	s := ds.server
	insertedSince := map[string][]bool{}
	newSince := func(heads []string, start int, end int) bool {
		key := strings.Join(heads, ",")
		mask, ok := insertedSince[key]
		if !ok {
			mask = ds.insertedSince(heads, text)
			insertedSince[key] = mask
		}
		// nil: cannot tell, everything counts as new
		return mask == nil || anyTrue(mask, start, end)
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
			if len(r.Heads) > 0 && !newSince(r.Heads, start, end) {
				continue
			}
			if !s.writtenBy(runeActors, start, end, r.ActorID) {
				continue
			}
			fromOldPath := func() bool {
				// the path the client knew holds only for links from before the move
				return !r.PageMoved || len(r.PagePathHeads) > 0 && !newSince(r.PagePathHeads, start, end)
			}
			serverWritten := func() bool { return s.serverWrote(runeActors, start, end) }
			d, ok := ds.destinationFor(raw, r, exists, fromOldPath, serverWritten)
			if !ok {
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
	return matches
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

// renameActorsChangedLocked schedules the rename worker when changes of an actor with a rename
// record reached the page. Caller holds mu.
func (ds *docSession) renameActorsChangedLocked(changes []*automerge.Change) {
	s := ds.server
	if s.reservations == nil || len(changes) == 0 {
		return
	}
	actors := make([]string, 0, 1)
	for _, ch := range changes {
		if a := ch.ActorID(); !slices.Contains(actors, a) {
			actors = append(actors, a)
		}
	}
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
