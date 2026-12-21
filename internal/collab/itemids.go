package collab

import (
	"fmt"
	"log"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/itemids"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
	automerge "github.com/automerge/automerge-go"
)

// SeedItemRegistry seeds a new item registry from the docs folder and the Automerge states of
// the state directory and writes the item ids into the sidecars, see docs/stable-ids.md
// sections 6 and 8. rebuild takes the ids of the states and of the done reservations before
// the legacy ids (--rebuild-item-ids). Call it before the first tree build and before the sync
// server opens the state directory.
func SeedItemRegistry(registry *itemids.Registry, tm *wiki.TreeManager, stateDir string, reservations []itemids.ReservationHint, rebuild bool) error {
	store, err := NewStateStore(stateDir)
	if err != nil {
		return err
	}
	entries := tm.ScanEntries()
	// active states without a page at their path (orphans of moves outside the server) are
	// archived: they become deleted states and never come back for another item
	documents := map[string]bool{}
	for _, e := range entries {
		if e.Type == wiki.TypeDocument {
			documents[e.Path] = true
		}
	}
	for _, meta := range store.Active() {
		if !documents[meta.Path] {
			log.Printf("The state of %s has no page at its path: archiving it", meta.Path)
			if err = store.ArchiveOne(meta.Path); err != nil {
				return fmt.Errorf("unable to archive the state of %s: %w", meta.Path, err)
			}
		}
	}
	active, deleted := store.Hints()
	assign, err := registry.Seed(entries, itemids.Hints{
		DocsRoot:      tm.RootPath(),
		ActiveStates:  active,
		DeletedStates: deleted,
		Reservations:  reservations,
		Rebuild:       rebuild,
	})
	if err != nil {
		return fmt.Errorf("unable to seed the item registry: %w", err)
	}
	if err = store.SetItemIDs(assign); err != nil {
		return fmt.Errorf("unable to write the item ids of the document states: %w", err)
	}
	return registry.MarkSeeded()
}

// lineUpStates moves the Automerge states whose item the registry knows at another path there:
// the rest of a move that a crash interrupted after the rename, see docs/stable-ids.md section 6
func (s *SyncServer) lineUpStates() {
	registry := s.treeManager.Registry()
	for _, meta := range s.store.Active() {
		if meta.ItemID == "" {
			continue
		}
		p, itemType, ok := registry.Path(meta.ItemID)
		if !ok || itemType != wiki.TypeDocument || p == meta.Path {
			continue
		}
		if s.store.Meta(p) != nil {
			log.Printf("The state of %s belongs at %s, which has a state of its own: leaving it", meta.Path, p)
			continue
		}
		log.Printf("Moving the state of %s to %s, where its page is since an interrupted move", meta.Path, p)
		if err := s.store.Move(meta.Path, p); err != nil {
			log.Printf("Unable to move the state of %s to %s: %v", meta.Path, p, err)
		}
	}
}

// finishStartupMoves runs the steps of the moves the first build applied after a restart that
// follow the registry: the reservations and the rename records move along, see
// docs/stable-ids.md section 6. Both are idempotent for the same old and new path.
func (s *SyncServer) finishStartupMoves(moves []itemids.Move) {
	if s.reservations == nil || len(moves) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.treeManager.LockFS()
	defer s.treeManager.UnlockFS()
	for _, m := range moves {
		s.reservations.Move(m.OldPath, m.NewPath)
		for _, meta := range s.store.Active() {
			if !wiki.IsInside(meta.Path, m.NewPath) || !s.reservations.HasRenameRecords(meta.UUID) {
				continue
			}
			s.reservations.PageMoved(meta.UUID, s.storedHeads(meta.Path))
		}
	}
}

// storedHeads returns the heads of the stored state of a document, nil if it cannot be read
func (s *SyncServer) storedHeads(relPath string) []string {
	_, saved, err := s.store.Load(relPath)
	if err != nil {
		log.Printf("Unable to read the heads of %s: %v", relPath, err)
		return nil
	}
	doc, err := automerge.Load(saved)
	if err != nil {
		log.Printf("Unable to read the heads of %s: %v", relPath, err)
		return nil
	}
	return formatHeads(doc.Heads())
}
