package collab

import (
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"slices"
	"sort"
	"strings"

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

// The largest history and the longest text of a page a client registers (4 MiB, the limit of
// the content API); variables for the tests
var (
	maxClientDocumentChanges = 100_000
	maxClientDocumentText    = 4 << 20
)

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
// of state, 4 MiB of text and 100 000 changes, no missing changes, the root has exactly the key
// content with exactly one value, a Text object, and the text has no "\r". The errors wrap
// ErrInvalidDocument.
func ParseClientDocument(state []byte) (*ClientDocument, error) {
	if len(state) == 0 {
		return nil, invalidDocument("the document state is empty")
	}
	if len(state) > MaxClientDocumentBytes {
		return nil, invalidDocument("the document state is larger than %d bytes", MaxClientDocumentBytes)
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
	var actors []string
	for _, c := range changes {
		actor := c.ActorID()
		if err = ValidateActorID(actor); err != nil {
			return nil, invalidDocument("%v", err)
		}
		if !slices.Contains(actors, actor) {
			actors = append(actors, actor)
		}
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
// its heads as the disk base, saved before the file is written with its text. A state indexed
// at the path without a file (the file went outside the server) is archived first. The caller
// holds s.mu and fsLock, and checked that nothing is at relPath. It returns the new epoch.
func (s *SyncServer) AdoptLocked(cd *ClientDocument, uuid string, relPath string) (string, error) {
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
	meta := &DocumentMeta{UUID: uuid, Path: relPath, Epoch: newRandomID(), DiskBaseHeads: cd.Heads}
	if err = s.store.Save(meta, cd.doc.Save()); err != nil {
		return "", err
	}
	if err = wiki.WriteFile(abs, []byte(cd.Text)); err != nil {
		// the client still has the page and registers it again
		if derr := s.store.Discard(meta); derr != nil {
			log.Printf("Unable to discard the state of %s after its file could not be written: %v", relPath, derr)
		}
		return "", err
	}
	return meta.Epoch, nil
}

// absPath is the absolute path of a path relative to the docs folder
func (s *SyncServer) absPath(relPath string) (string, error) {
	root := filepath.Clean(s.treeManager.RootPath())
	abs := filepath.Join(root, filepath.FromSlash(relPath))
	if !strings.HasPrefix(abs, root+string(filepath.Separator)) {
		return "", fmt.Errorf("the path %s is outside of the docs folder", relPath)
	}
	return abs, nil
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
	d := s.treeManager.GetDocument(s.treeManager.IDOfRelPath(relPath))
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
			item, _, ok := s.ResolveRedirect(s.treeManager.IDOfRelPath(target), "")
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
