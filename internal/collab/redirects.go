package collab

import (
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/references"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
)

const redirectsFile = "redirects.json"

// RedirectEntry records that an item moved, see docs/references.md section 7
type RedirectEntry struct {
	Time    time.Time `json:"time"`
	Type    string    `json:"type"`
	OldPath string    `json:"oldPath"`
	NewPath string    `json:"newPath"`
	// UUID and Epoch identify the Automerge state of a document, if it had one
	UUID      string `json:"uuid,omitempty"`
	Epoch     string `json:"epoch,omitempty"`
	AccountID string `json:"accountId,omitempty"`
}

// RedirectStore is the durable, append-only table of moved items in the state directory.
// It maps the ids of old paths to the items' current paths.
type RedirectStore struct {
	file string
	// idOf derives the id of a path relative to the docs folder
	idOf func(relPath string) string

	mu      sync.Mutex
	entries []RedirectEntry
	// byOldID maps an old id to the indexes of its entries, oldest first
	byOldID map[string][]int
	// byOldPath maps an old path to the indexes of its entries, oldest first
	byOldPath map[string][]int
}

// NewRedirectStore loads the redirect table of the state directory
func NewRedirectStore(stateDir string, idOf func(relPath string) string) (*RedirectStore, error) {
	rs := &RedirectStore{file: filepath.Join(stateDir, redirectsFile), idOf: idOf, byOldID: map[string][]int{}, byOldPath: map[string][]int{}}
	data, err := os.ReadFile(rs.file)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err == nil {
		if err = json.Unmarshal(data, &rs.entries); err != nil {
			// never overwrite a table that cannot be read: keep it aside and start a new one
			aside := rs.file + ".corrupt-" + time.Now().UTC().Format("20060102T150405Z")
			log.Printf("The redirect table %s cannot be read, moving it to %s: %v", rs.file, aside, err)
			if rerr := os.Rename(rs.file, aside); rerr != nil {
				return nil, rerr
			}
			rs.entries = nil
		}
	}
	for i, e := range rs.entries {
		rs.index(i, e)
	}
	return rs, nil
}

// Append adds entries and writes the table. On error nothing is added.
func (rs *RedirectStore) Append(entries ...RedirectEntry) error {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	all := append(append([]RedirectEntry(nil), rs.entries...), entries...)
	data, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return err
	}
	if err = wiki.WriteFile(rs.file, data); err != nil {
		return err
	}
	for i := len(rs.entries); i < len(all); i++ {
		rs.index(i, all[i])
	}
	rs.entries = all
	return nil
}

// index adds the entry with index i to the lookups. Caller holds mu or owns rs.
func (rs *RedirectStore) index(i int, e RedirectEntry) {
	id := rs.idOf(e.OldPath)
	rs.byOldID[id] = append(rs.byOldID[id], i)
	rs.byOldPath[e.OldPath] = append(rs.byOldPath[e.OldPath], i)
}

// hasEntries reports whether anything was ever moved
func (rs *RedirectStore) hasEntries() bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return len(rs.entries) > 0
}

// redirectResolver answers where an item is now
type redirectResolver struct {
	// stateByUUID returns the current path and epoch of a document's Automerge state, ok is
	// false if it is not active (deleted or unknown)
	stateByUUID func(uuid string) (path string, epoch string, ok bool)
	// exists reports whether an item of the type exists at the path
	exists func(itemType string, relPath string) bool
}

// resolved is the result of a redirect lookup
type resolved struct {
	Entry RedirectEntry
	Path  string
	Epoch string
}

// Resolve returns where the item with the old id is now, trying the newest entries first.
// With epoch set, only documents whose Automerge state has that epoch match.
func (rs *RedirectStore) Resolve(id string, epoch string, r redirectResolver) (resolved, bool) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.resolveLocked(rs.byOldID[id], epoch, r)
}

// ResolvePath returns where the item that moved away from an old path is now, trying the newest
// entries first
func (rs *RedirectStore) ResolvePath(oldPath string, r redirectResolver) (resolved, bool) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.resolveLocked(rs.byOldPath[oldPath], "", r)
}

// resolveLocked resolves the entries with the indexes. Caller holds mu.
func (rs *RedirectStore) resolveLocked(indexes []int, epoch string, r redirectResolver) (resolved, bool) {
	for _, i := range slices.Backward(indexes) {

		e := rs.entries[i]
		if e.UUID != "" && r.stateByUUID != nil {
			if p, ep, ok := r.stateByUUID(e.UUID); ok && (epoch == "" || ep == epoch) && r.exists(e.Type, p) {
				return resolved{Entry: e, Path: p, Epoch: ep}, true
			}
			continue
		}
		if epoch != "" {
			continue
		}
		// follow the later moves of the path
		current := e.NewPath
		for j := i + 1; j < len(rs.entries); j++ {
			if later := rs.entries[j]; later.Type == e.Type && later.OldPath == current {
				current = later.NewPath
			}
		}
		if r.exists(e.Type, current) {
			return resolved{Entry: e, Path: current}, true
		}
	}
	return resolved{}, false
}

// ResolveRedirect returns the current item of an old id. With epoch set, only a document whose
// Automerge state has that epoch matches.
func (s *SyncServer) ResolveRedirect(id string, epoch string) (*references.ItemRef, RedirectEntry, bool) {
	return s.ResolveRedirectIn(references.NewTreeLookup(s.treeManager.Root()), id, epoch)
}

// ResolveRedirectIn is resolveRedirect on an existing lookup of the tree
func (s *SyncServer) ResolveRedirectIn(lookup *references.TreeLookup, id string, epoch string) (*references.ItemRef, RedirectEntry, bool) {
	itemAt := lookupItemAt(lookup)
	res, ok := s.redirects.Resolve(id, epoch, s.redirectResolver(itemAt))
	if !ok {
		return nil, RedirectEntry{}, false
	}
	item := itemAt(res.Entry.Type, res.Path)
	if item == nil || item.ID == id {
		return nil, RedirectEntry{}, false
	}
	return item, res.Entry, true
}

// redirectResolver resolves redirect entries against the active Automerge states and a tree
func (s *SyncServer) redirectResolver(itemAt func(itemType string, p string) *references.ItemRef) redirectResolver {
	return redirectResolver{
		stateByUUID: func(uuid string) (string, string, bool) {
			meta := s.store.ByUUID(uuid)
			if meta == nil {
				return "", "", false
			}
			return meta.Path, meta.Epoch, true
		},
		exists: func(itemType string, p string) bool { return itemAt(itemType, p) != nil },
	}
}

// lookupItemAt returns a function that gives the item of a type at a path of the lookup, or nil
func lookupItemAt(lookup *references.TreeLookup) func(itemType string, p string) *references.ItemRef {
	return func(itemType string, p string) *references.ItemRef {
		switch itemType {
		case wiki.TypeDocument:
			if d := lookup.Documents[p]; d != nil {
				return references.DocumentRef(d)
			}
		case wiki.TypeResource:
			if r := lookup.Resources[p]; r != nil {
				return references.ResourceRef(r)
			}
		case wiki.TypeSection:
			if sec := lookup.Sections[p]; sec != nil {
				return references.SectionRef(sec)
			}
		}
		return nil
	}
}

// documentRedirect decides whether a websocket client that sent hello for documentID with
// epoch must go to another document, see docs/references.md section 7. It returns the id to
// redirect to, or "".
func (s *SyncServer) documentRedirect(documentID string, epoch string) string {
	d := s.treeManager.GetDocument(documentID)
	if d == nil {
		if epoch != "" {
			if item, _, ok := s.ResolveRedirect(documentID, epoch); ok && item.Type == wiki.TypeDocument {
				return item.ID
			}
		}
		if item, _, ok := s.ResolveRedirect(documentID, ""); ok && item.Type == wiki.TypeDocument {
			return item.ID
		}
		return ""
	}
	if epoch == "" || s.documentEpoch(d) == epoch {
		return ""
	}
	// the client holds another lineage: the document that moved away from this path
	if item, _, ok := s.ResolveRedirect(documentID, epoch); ok && item.Type == wiki.TypeDocument {
		return item.ID
	}
	return ""
}

// documentEpoch returns the epoch of a document's Automerge state, or "" if it has none
func (s *SyncServer) documentEpoch(d *wiki.Document) string {
	rel, err := s.relPath(d.Path)
	if err != nil {
		return ""
	}
	s.mu.Lock()
	session := s.sessions[rel]
	s.mu.Unlock()
	if session != nil {
		session.mu.Lock()
		defer session.mu.Unlock()
		if !session.closed {
			return session.meta.Epoch
		}
	}
	if meta := s.store.Meta(rel); meta != nil {
		return meta.Epoch
	}
	return ""
}
