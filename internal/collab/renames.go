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
	// renameRetryDelay is how long the worker waits before it tries a page again whose
	// authorship it could not get
	renameRetryDelay = 5 * time.Second
	// renameAttempts limits how often one run waits for an authorship job
	renameAttempts = 3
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

	// renameQueue holds the pages the worker has to look at
	renameQueue struct {
		mu    sync.Mutex
		pages map[string]struct{}
		wake  chan struct{}
	}
)

// ScheduleRenames asks the rename worker to apply the rename records of a page (by the uuid of
// its state). It never blocks.
func (s *SyncServer) ScheduleRenames(pageUUID string) {
	if pageUUID == "" {
		return
	}
	s.renames.mu.Lock()
	s.renames.pages[pageUUID] = struct{}{}
	s.renames.mu.Unlock()
	select {
	case s.renames.wake <- struct{}{}:
	default:
	}
}

// renameWorker applies rename records, one page at a time
func (s *SyncServer) renameWorker() {
	defer close(s.renamesDone)
	for {
		select {
		case <-s.stop:
			return
		case <-s.renames.wake:
		}
		s.renames.mu.Lock()
		pages := make([]string, 0, len(s.renames.pages))
		for p := range s.renames.pages {
			pages = append(pages, p)
		}
		clear(s.renames.pages)
		s.renames.mu.Unlock()
		sort.Strings(pages)
		for _, p := range pages {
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
// lock is taken: the reservations mutex comes after it.
func (s *SyncServer) applyRenames(pageUUID string) {
	if s.reservations == nil {
		return
	}
	for range renameAttempts {
		records := s.reservations.RenameRecords(pageUUID)
		if len(records) == 0 {
			return
		}
		meta := s.store.ByUUID(pageUUID)
		if meta == nil {
			// not loaded yet or deleted; a page that was never saved has no records
			return
		}
		d := s.treeManager.GetDocument(s.treeManager.IDOfRelPath(meta.Path))
		if d == nil {
			return
		}
		var job *authorshipJob
		err := s.withSession(d, func(ds *docSession) error {
			if ds.meta.UUID == pageUUID {
				job = ds.applyRenamesLocked(records)
			}
			return nil
		})
		if err != nil {
			log.Printf("Unable to rewrite the links of %s to renamed uploads: %v", meta.Path, err)
			s.retryRenamesLater(pageUUID)
			return
		}
		if job == nil {
			return
		}
		// the authorship needs a job: wait for it and look again
		select {
		case <-job.done:
		case <-s.stop:
			return
		}
		if job.err != nil {
			log.Printf("No authorship of %s for the links to renamed uploads, trying again later: %v", meta.Path, job.err)
			s.retryRenamesLater(pageUUID)
			return
		}
	}
	s.retryRenamesLater(pageUUID)
}

func (s *SyncServer) retryRenamesLater(pageUUID string) {
	time.AfterFunc(renameRetryDelay, func() {
		select {
		case <-s.stop:
		default:
			s.ScheduleRenames(pageUUID)
		}
	})
}

// applyRenamesLocked rewrites the links that the records cover, as one server change, and
// stores the result in the records. It returns the authorship job to wait for when the
// authorship is not at hand; then nothing is changed, links are never rewritten without it.
// Caller holds mu.
func (ds *docSession) applyRenamesLocked(records []RenameRecord) *authorshipJob {
	if ds.closed {
		return nil
	}
	heads := ds.doc.Heads()
	formatted := formatHeads(heads)
	var due []RenameRecord
	for _, r := range records {
		if !sameStringSet(r.Heads, formatted) {
			due = append(due, r)
		}
	}
	if len(due) == 0 {
		return nil
	}
	text, err := ds.text()
	if err != nil {
		return nil
	}
	authorship, job := ds.authorshipOrJobLocked()
	if authorship == nil {
		return job
	}
	if !sameStringSet(authorship.Heads, formatted) {
		// cannot happen: the authorship of the session is at its heads
		return nil
	}
	s := ds.server
	runeActors := actorsByRune(authorship.Runs, utf8.RuneCountInString(text))
	newSince := map[string][]bool{}

	type match struct {
		edit   references.TextEdit
		record int
	}
	var matches []match
	refs := references.ParseReferences(text)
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
	for _, ref := range refs {
		startRune, endRune := runeAt(ref.Start), runeAt(ref.End)
		raw := ref.DestinationText()
		for i, r := range due {
			d, ok := ds.destinationFor(raw, r)
			if !ok {
				continue
			}
			if len(r.Heads) > 0 {
				key := strings.Join(r.Heads, ",")
				mask, ok := newSince[key]
				if !ok {
					mask = ds.insertedSince(r.Heads, text)
					newSince[key] = mask
				}
				if mask != nil && !anyTrue(mask, startRune, endRune) {
					continue
				}
			}
			if !s.writtenBy(runeActors, startRune, endRune, r.ActorID) {
				continue
			}
			replacement := ref.EscapeReplacement(references.RewriteDestination(d, ds.meta.Path, r.Final))
			matches = append(matches, match{edit: references.TextEdit{Start: ref.Start, End: ref.End, Replacement: replacement, Line: ref.Line}, record: i})
			break
		}
	}

	sort.Slice(matches, func(i, j int) bool { return matches[i].edit.Start < matches[j].edit.Start })
	ranges := make([][]TextRange, len(due))
	if len(matches) > 0 {
		edits := make([]references.TextEdit, len(matches))
		for i, m := range matches {
			edits[i] = m.edit
		}
		if err = ds.applyServerEditsLocked(text, edits, "update links to uploads the server renamed"); err != nil {
			log.Printf("Unable to rewrite the links of %s to renamed uploads: %v", ds.meta.Path, err)
			return nil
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
		s.reservations.StoreRename(r)
	}
	return nil
}

// destinationFor parses a destination as the client may have written it: from the page's
// current path, or from the path the page had for the client. ok is true when it points to one
// of the record's paths.
func (ds *docSession) destinationFor(raw string, r RenameRecord) (references.Destination, bool) {
	for _, from := range []string{ds.meta.Path, r.PagePath} {
		if from == "" {
			continue
		}
		d, ok := references.ParseDestination(from, raw)
		if ok && !d.Outside && (slices.Contains(r.From, d.Path) || slices.Contains(r.Earlier, d.Path)) {
			return d, true
		}
	}
	return references.Destination{}, false
}

// insertedSince marks the code points of text that changes after heads inserted, by a diff
// with the text at heads (as the authorship does). nil means it cannot tell: everything counts
// as new.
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

// writtenBy reports whether every code point of [start, end) was inserted by the actor or by an
// actor of the server's pseudo user (a server rewrite in between, like a folder move)
func (s *SyncServer) writtenBy(runeActors []string, start int, end int, actor string) bool {
	if start >= end || end > len(runeActors) {
		return false
	}
	for _, a := range runeActors[start:end] {
		if a != actor && s.actors.Owner(a) != ActorUserServer {
			return false
		}
	}
	return true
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

// renameActorsChanged schedules the rename worker when changes of an actor with a rename record
// reached the page. Caller holds mu.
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
