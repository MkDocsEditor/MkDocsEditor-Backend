package collab

import (
	"cmp"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/itemids"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/references"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
	automerge "github.com/automerge/automerge-go"
)

// Pages created offline: the server adopts the Automerge document a client made, see
// docs/offline-resources.md section 7.

const (
	// MaxClientDocumentBytes is the largest saved state of a page a client registers
	MaxClientDocumentBytes = 4 << 20
)

// The bounds of a page a client registers, variables for the tests. Loading costs about 2 µs
// and 1 KiB of memory per operation, so a million operations take about 2 s and 1 GiB; the text
// may have half as many bytes, which leaves room for its history. See
// docs/offline-resources.md section 7.
var (
	maxClientDocumentChanges  = 100_000
	maxClientDocumentOps      = 1_000_000
	maxClientDocumentText     = 512 << 10
	maxClientDocumentActors   = 64
	maxClientDocumentInflated = 16 << 20
)

// loadSlots limits the heavy Automerge work that runs at the same time outside the lock of the
// sync server: client documents that are scanned and loaded, and large sync messages that are
// decoded and applied. A holder takes no lock of the sync server; it may take the lock of one
// session.
var loadSlots = make(chan struct{}, 2)

// ErrInvalidDocument is a client document that the server does not adopt
var ErrInvalidDocument = errors.New("invalid document")

// ClientDocument is an Automerge document that a client created offline, checked for adoption
type ClientDocument struct {
	doc *automerge.Doc
	// Text is the content of the document
	Text string
	// Heads are the heads of the document
	Heads []string
	// Actors are the actors of its changes, sorted
	Actors []string
}

func invalidDocument(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidDocument, fmt.Sprintf(format, args...))
}

// ParseClientDocument loads and checks the saved state of a page a client created: at most 4 MiB
// of state, 512 KiB of text, a million operations, 100 000 changes and 64 actors, no missing
// changes, the root has exactly the key content with exactly one value, a Text object, and the
// text has no "\r". The operations, changes and actors are counted before the state is loaded,
// see docscan.go. At most two states are scanned and loaded at the same time. The errors wrap
// ErrInvalidDocument.
func ParseClientDocument(state []byte) (*ClientDocument, error) {
	if len(state) == 0 {
		return nil, invalidDocument("the document state is empty")
	}
	if len(state) > MaxClientDocumentBytes {
		return nil, invalidDocument("the document state is larger than %d bytes", MaxClientDocumentBytes)
	}
	loadSlots <- struct{}{}
	defer func() { <-loadSlots }()
	if _, err := scanDocument(state, docLimits{ops: int64(maxClientDocumentOps), changes: int64(maxClientDocumentChanges),
		actors: int64(maxClientDocumentActors), inflated: int64(maxClientDocumentInflated)}); err != nil {
		return nil, invalidDocument("%v", err)
	}
	doc, err := automerge.Load(state)
	if err != nil {
		return nil, invalidDocument("the document state cannot be loaded: %v", err)
	}
	missing, err := doc.MissingDeps()
	if err != nil {
		return nil, invalidDocument("the changes of the document cannot be read: %v", err)
	}
	if len(missing) > 0 {
		return nil, invalidDocument("the document lacks %d changes that its changes depend on", len(missing))
	}
	changes, err := doc.Changes()
	if err != nil {
		return nil, invalidDocument("the changes of the document cannot be read: %v", err)
	}
	if len(changes) == 0 {
		return nil, invalidDocument("the document has no changes")
	}
	if len(changes) > maxClientDocumentChanges {
		return nil, invalidDocument("the document has more than %d changes", maxClientDocumentChanges)
	}
	seen := map[string]bool{}
	var actors []string
	for _, c := range changes {
		actor := c.ActorID()
		if seen[actor] {
			continue
		}
		if len(seen) == maxClientDocumentActors {
			return nil, invalidDocument("the document has more than %d actors", maxClientDocumentActors)
		}
		if err = ValidateActorID(actor); err != nil {
			return nil, invalidDocument("%v", err)
		}
		seen[actor] = true
		actors = append(actors, actor)
	}
	slices.Sort(actors)
	keys, err := doc.RootMap().Keys()
	if err != nil {
		return nil, invalidDocument("the root of the document cannot be read: %v", err)
	}
	if len(keys) != 1 || keys[0] != ContentKey {
		return nil, invalidDocument("the root of the document must have exactly the key %q, it has %v", ContentKey, keys)
	}
	values, err := doc.RootMap().GetAll(ContentKey)
	if err != nil {
		return nil, invalidDocument("the content of the document cannot be read: %v", err)
	}
	if len(values) != 1 {
		return nil, invalidDocument("the key %q has %d conflicting values", ContentKey, len(values))
	}
	if values[0].Kind() != automerge.KindText {
		return nil, invalidDocument("the key %q must be a text", ContentKey)
	}
	text, err := values[0].Text().Get()
	if err != nil {
		return nil, invalidDocument("the text of the document cannot be read: %v", err)
	}
	if len(text) > maxClientDocumentText {
		return nil, invalidDocument("the text is longer than %d bytes", maxClientDocumentText)
	}
	if strings.Contains(text, "\r") {
		return nil, invalidDocument("the text has carriage returns (\\r): lines end with \\n only")
	}
	return &ClientDocument{doc: doc, Text: text, Heads: formatHeads(doc.Heads()), Actors: actors}, nil
}

// LockSync takes the lock of the sync server and returns the function that releases it. Page
// registrations hold it around the tree lock, see the lock order in
// docs/offline-resources.md section 21.
func (s *SyncServer) LockSync() func() {
	s.mu.Lock()
	return s.mu.Unlock
}

// UUIDExists reports whether a document state with the uuid exists, active or deleted
func (s *SyncServer) UUIDExists(uuid string) bool {
	return s.store.UUIDExists(uuid)
}

// PageBusyLocked reports whether a document is loaded at the path, which an adoption may not
// take. Caller holds s.mu.
func (s *SyncServer) PageBusyLocked(relPath string) bool {
	return s.sessions[relPath] != nil
}

// StateByUUID returns the current path and the epoch of the active document state with the uuid
func (s *SyncServer) StateByUUID(uuid string) (relPath string, epoch string, ok bool) {
	meta := s.store.ByUUID(uuid)
	if meta == nil {
		return "", "", false
	}
	return meta.Path, meta.Epoch, true
}

// AdoptLocked makes a client document the state of a new page at relPath: the uuid, a new epoch,
// its heads as the disk base, saved before the file is written with its text. The meta keeps the
// account and the adopted heads, so a repeated registration finds the page (RecoverAdoptionLocked).
// A state indexed at the path without a file (the file went outside the server) is archived
// first. When the state or the file cannot be written, nothing stays. itemID is the id of the
// new page in the item registry. The caller holds s.mu and fsLock, and checked that nothing is
// at relPath. It returns the new epoch.
func (s *SyncServer) AdoptLocked(cd *ClientDocument, uuid string, relPath string, accountID string, itemID string) (string, error) {
	if s.closed {
		return "", errors.New("server is shutting down")
	}
	if s.sessions[relPath] != nil {
		return "", fmt.Errorf("the document %s is loaded", relPath)
	}
	if s.store.UUIDExists(uuid) {
		return "", fmt.Errorf("a document state with the uuid %s exists", uuid)
	}
	abs, err := s.absPath(relPath)
	if err != nil {
		return "", err
	}
	if s.store.Meta(relPath) != nil {
		if err = s.store.Archive(relPath); err != nil {
			return "", err
		}
	}
	epoch := newRandomID()
	meta := &DocumentMeta{UUID: uuid, ItemID: itemID, Path: relPath, Epoch: epoch, DiskBaseHeads: cd.Heads,
		AdoptedBy: accountID, AdoptedHeads: cd.Heads, AdoptedEpoch: epoch}
	// the client still has the page and registers it again
	discard := func(what string, cause error) {
		if derr := s.store.Discard(meta); derr != nil {
			log.Printf("Unable to discard the state of %s after %s could not be written (%v): %v", relPath, what, cause, derr)
		}
	}
	if err = s.store.Save(meta, cd.doc.Save()); err != nil {
		discard("its state", err)
		return "", err
	}
	err = s.treeManager.WriteNewItem(wiki.TypeDocument, relPath, itemID, itemids.OriginReservation, accountID, func() error {
		return wiki.WriteFile(abs, []byte(cd.Text))
	})
	if err != nil {
		discard("its file", err)
		return "", err
	}
	return meta.Epoch, nil
}

// Adoption is a page created offline that the server adopted
type Adoption struct {
	// Path is where the page is now, Epoch and Heads are those of the adoption
	Path  string
	Epoch string
	Heads []string
	// Written is true when the file was missing and was written again
	Written bool
	// Deleted is true when the file is missing and was deleted, not lost in a crash: its folder
	// is gone, or the page changed after its adoption
	Deleted bool
}

// RecoverAdoptionLocked finds the page that an account registered with the uuid: the answer to a
// repeated registration whose first answer was lost, or whose registration row could not be
// saved. A missing file is written again from the state only when it was lost in a crash
// between the state and the file: the state is still the adopted one (its heads and the disk
// base are the adopted heads) and the folder is there. Otherwise the file was deleted outside
// the server (git pull) and the answer is Deleted. ok is false when no active state with the
// uuid was adopted for the account. The caller holds s.mu and fsLock.
func (s *SyncServer) RecoverAdoptionLocked(uuid string, accountID string) (*Adoption, bool, error) {
	meta := s.store.ByUUID(uuid)
	if meta == nil || meta.AdoptedBy == "" || meta.AdoptedBy != accountID {
		return nil, false, nil
	}
	// the adopted heads belong to the epoch of the adoption, also after a compaction
	a := &Adoption{Path: meta.Path, Epoch: cmp.Or(meta.AdoptedEpoch, meta.Epoch), Heads: meta.AdoptedHeads}
	if meta.Epoch != "" && s.sessions[meta.Path] == nil {
		abs, err := s.absPath(meta.Path)
		if err != nil {
			return nil, false, err
		}
		exists, err := wiki.FileExists(abs)
		if err != nil {
			return nil, false, err
		}
		if !exists {
			if info, err := os.Lstat(filepath.Dir(abs)); err != nil || !info.IsDir() || !sameHeadStrings(meta.DiskBaseHeads, meta.AdoptedHeads) {
				a.Deleted = true
				return a, true, nil
			}
			_, data, err := s.store.Load(meta.Path)
			if err != nil {
				return nil, false, err
			}
			doc, err := automerge.Load(data)
			if err != nil {
				return nil, false, err
			}
			if !sameHeadStrings(formatHeads(doc.Heads()), meta.AdoptedHeads) {
				a.Deleted = true
				return a, true, nil
			}
			text, err := doc.Path(ContentKey).Text().Get()
			if err != nil {
				return nil, false, err
			}
			write := func() error { return wiki.WriteFile(abs, []byte(text)) }
			if meta.ItemID != "" && s.treeManager.Registry().Exists(meta.ItemID) {
				// the file was written once and is gone since: deleted, not lost in a crash
				a.Deleted = true
				return a, true, nil
			}
			if meta.ItemID != "" {
				// the page keeps the id it got at its adoption
				err = s.treeManager.WriteNewItem(wiki.TypeDocument, meta.Path, meta.ItemID, itemids.OriginReservation, accountID, write)
			} else {
				err = write()
			}
			if err != nil {
				return nil, false, err
			}
			a.Written = true
		}
	}
	return a, true, nil
}

// sameHeadStrings reports whether two lists of formatted heads have the same heads
func sameHeadStrings(a []string, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// absPath is the absolute path of a path relative to the docs folder
func (s *SyncServer) absPath(relPath string) (string, error) {
	if relPath == "" {
		return "", errors.New("no path")
	}
	return wiki.Within(s.treeManager.RootPath(), filepath.FromSlash(relPath))
}

// FinishAdoption runs the server's rewrites on an adopted page, as one server change after the
// adopted heads: its links were written from the requested path, so a link to an item that is
// there points to it from the final path (as the move engine rewrites a moved page), and a link
// to an old path of a moved item points to where the item is now (the late fix, from the
// requested path). Links to files on their way or renamed by the server stay. It takes s.mu.
func (s *SyncServer) FinishAdoption(uuid string, requestedPath string) {
	relPath, _, ok := s.StateByUUID(uuid)
	if !ok {
		return
	}
	d := s.treeManager.DocumentAt(relPath)
	if d == nil {
		log.Printf("The adopted page %s is not in the tree", relPath)
		return
	}
	err := s.withSession(d, func(ds *docSession) error {
		if ds.meta.UUID != uuid {
			return nil
		}
		text, err := ds.text()
		if err != nil {
			return err
		}
		edits := s.adoptedPageEdits(text, uuid, requestedPath, relPath)
		if len(edits) == 0 {
			return nil
		}
		if err = ds.applyServerEditsLocked(text, edits, "update references of a page created offline"); err != nil {
			return err
		}
		log.Printf("Updated %d references of %s, created offline as %s", len(edits), relPath, requestedPath)
		ds.scheduleFlushLocked()
		ds.broadcastSyncLocked()
		return nil
	})
	if err != nil {
		log.Printf("Unable to update the references of the adopted page %s: %v", relPath, err)
	}
}

// adoptedPageEdits are the edits of FinishAdoption
func (s *SyncServer) adoptedPageEdits(text string, uuid string, requestedPath string, finalPath string) []references.TextEdit {
	var lookup *references.TreeLookup
	var edits []references.TextEdit
	for _, r := range references.ParseReferences(text) {
		raw := r.DestinationText()
		d, ok := references.ParseDestination(requestedPath, raw)
		if !ok || d.Outside {
			continue
		}
		if lookup == nil {
			lookup = references.NewTreeLookup(s.treeManager.Root())
		}
		target := d.Path
		switch {
		case lookup.Resolve(target) != nil || s.isReserved(target):
		case s.reservations != nil && s.reservations.RenamedFrom(uuid, target):
			// the rename worker takes it to the file the server renamed
		default:
			item, ok := s.MovedFrom(target)
			if !ok {
				// broken: stays as written
				continue
			}
			target = item.Path
		}
		if same, ok := references.ParseDestination(finalPath, raw); ok && !same.Outside && same.Path == target {
			continue
		}
		edits = append(edits, references.TextEdit{Start: r.Start, End: r.End,
			Replacement: r.EscapeReplacement(references.RewriteDestination(d, finalPath, target)), Line: r.Line})
	}
	sort.Slice(edits, func(i, j int) bool { return edits[i].Start < edits[j].Start })
	return edits
}
