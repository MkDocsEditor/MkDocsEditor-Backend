package collab

import (
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/references"
)

// PathHistory answers where the items that moved away from a path are now. The late fix, the
// reservations and the broken references need old paths, not old ids, see docs/stable-ids.md
// section 4.
type PathHistory interface {
	// MovedFrom returns the item of the newest move away from oldPath that still exists. ok is
	// false if there is none, or if that item is at oldPath again.
	MovedFrom(oldPath string) (*references.ItemRef, bool)
}

var _ PathHistory = (*SyncServer)(nil)

// MovedFrom implements PathHistory
func (s *SyncServer) MovedFrom(oldPath string) (*references.ItemRef, bool) {
	return s.movedFromIn(references.NewTreeLookup(s.treeManager.Root()), oldPath)
}

// movedFromIn is MovedFrom on an existing lookup of the tree
func (s *SyncServer) movedFromIn(lookup *references.TreeLookup, oldPath string) (*references.ItemRef, bool) {
	if !s.hasMoves() {
		return nil, false
	}
	itemAt := lookupItemAt(lookup)
	res, ok := s.redirects.ResolvePath(oldPath, s.redirectResolver(itemAt))
	if !ok {
		return nil, false
	}
	item := itemAt(res.Entry.Type, res.Path)
	if item == nil || item.Path == oldPath {
		return nil, false
	}
	return item, true
}

// hasMoves reports whether any item was ever moved
func (s *SyncServer) hasMoves() bool {
	return s.redirects.hasEntries()
}
