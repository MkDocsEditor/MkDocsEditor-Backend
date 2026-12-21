package collab

import (
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/references"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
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

// MovedFrom implements PathHistory with the path history of the item registry: the item with
// the id of the newest move away from the path, wherever it is now
func (s *SyncServer) MovedFrom(oldPath string) (*references.ItemRef, bool) {
	tm := s.treeManager
	for _, id := range tm.Registry().MovedFrom(oldPath) {
		var item *references.ItemRef
		if d := tm.GetDocument(id); d != nil {
			item = references.DocumentRef(d)
		} else if r := tm.GetResource(id); r != nil {
			item = references.ResourceRef(r)
		} else if sec := tm.GetSection(id); sec != nil {
			item = references.SectionRef(sec)
		}
		if item == nil {
			continue
		}
		if item.Path == oldPath {
			return nil, false
		}
		return item, true
	}
	return nil, false
}

// reservedPath is a path reserved for a file on its way, with the id of that file
type reservedPath struct {
	path string
	id   string
}

// reservedBelow returns the reserved paths a move takes along. Caller holds s.mu and fsLock.
func (s *SyncServer) reservedBelow(op *moveOp) []reservedPath {
	if s.reservations == nil {
		return nil
	}
	var out []reservedPath
	for _, p := range s.reservations.ReservedBelow(op.oldRel) {
		out = append(out, reservedPath{path: p, id: s.reservations.ItemID(p)})
	}
	return out
}

// documentHasEpoch reports whether the epoch is the one of a document's Automerge state, or
// one a compaction of it replaced
func (s *SyncServer) documentHasEpoch(d *wiki.Document, epoch string) bool {
	meta := s.documentMeta(d)
	return meta != nil && meta.HasEpoch(epoch)
}
