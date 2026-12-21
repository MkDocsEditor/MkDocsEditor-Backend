package collab

import (
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
)

// MsgReservationsChanged tells the events connections that GET /reservations/ changed, see
// docs/offline-resources.md section 5
const MsgReservationsChanged = "reservations-changed"

// reservationsChangedInterval is the shortest time between two reservations-changed messages
const reservationsChangedInterval = time.Second

// Reservations are the paths of files that clients registered and are still sending, see
// docs/offline-resources.md. The sync server reaches internal/reservations only through this
// interface. Its methods take only the lock of the reservations, never fsLock or a session
// lock: they are called with those held (lock order s.mu, fsLock, ds.mu, reservations).
type Reservations interface {
	// IsReserved reports whether a file is on its way to the path
	IsReserved(relPath string) bool
	// Blocks reports whether the path is reserved or a reservation lies below it
	Blocks(relPath string) bool
	// ReservedBelow returns the reserved paths at or below dir
	ReservedBelow(dir string) []string
	// Move moves the reservations at or below oldRel to newRel, and the paths of the rename
	// records. Caller holds s.mu and fsLock.
	Move(oldRel string, newRel string)
	// RenameRecords returns the active rename records of a page (by the uuid of its state)
	RenameRecords(pageUUID string) []RenameRecord
	// StoreRename stores the heads and ranges of a run of the rename worker
	StoreRename(r RenameRecord)
	// RenamedFrom reports whether a path is one a client's links in the page may point to
	// while an active rename record takes them to another path
	RenamedFrom(pageUUID string, relPath string) bool
	// HasRenameActor reports whether the page has an active rename record of one of the actors
	HasRenameActor(pageUUID string, actors []string) bool
	// RenamePages returns the pages with active rename records
	RenamePages() []string
	// HasRenameRecords reports whether a page has rename records, active or not
	HasRenameRecords(pageUUID string) bool
	// PageMoved notes that a page moved, with its heads at the move, for its rename records.
	// Caller holds s.mu and fsLock.
	PageMoved(pageUUID string, heads []string)
	// CopyRenameActor copies the rename records of an actor in a page to another actor of the
	// same subject: a transfer of an archived epoch writes its changes with a fresh actor
	CopyRenameActor(pageUUID string, from string, to string)
}

// SetReservations connects the reservations: moves take them along and the late fix leaves
// links to reserved paths alone. Call it before serving requests.
func (s *SyncServer) SetReservations(r Reservations) {
	s.reservations = r
	s.scheduleAllRenames()
}

// isReserved reports whether a file is on its way to the path
func (s *SyncServer) isReserved(relPath string) bool {
	return s.reservations != nil && s.reservations.IsReserved(relPath)
}

// renamedFrom reports whether a path is one a client's links in the document at sourcePath
// may point to while a rename record takes them elsewhere
func (s *SyncServer) renamedFrom(sourcePath string, relPath string) bool {
	if s.reservations == nil {
		return false
	}
	meta := s.store.Meta(sourcePath)
	return meta != nil && s.reservations.RenamedFrom(meta.UUID, relPath)
}

// ReservationsChanged schedules a reservations-changed message, at most one per second. It
// never blocks.
func (s *SyncServer) ReservationsChanged() {
	select {
	case s.reservationChanges <- struct{}{}:
	default:
	}
}

// BindActor binds an unbound actor id to an account. It returns ErrForeignActor if the actor
// belongs to someone else.
func (s *SyncServer) BindActor(actorID string, accountID string) error {
	_, err := s.actors.Bind(actorID, accountID)
	return err
}

// ActorOwner returns the account (or pseudo user) an actor id is bound to, "" if unbound
func (s *SyncServer) ActorOwner(actorID string) string {
	return s.actors.Owner(actorID)
}

// DocumentPathByUUID returns the current path of the document whose active Automerge state has
// the uuid. ok is false if the state is unknown or deleted. It does not take s.mu or fsLock.
func (s *SyncServer) DocumentPathByUUID(uuid string) (string, bool) {
	meta := s.store.ByUUID(uuid)
	if meta == nil || s.treeManager.DocumentAt(meta.Path) == nil {
		return "", false
	}
	return meta.Path, true
}

// DocumentByID returns the current path and the state uuid of the document a client knows by
// id and epoch: the document with the id if its state has the epoch, else where the redirect
// table says that lineage went. ok is false if it was deleted. It takes s.mu, so it must not be
// called with fsLock held.
func (s *SyncServer) DocumentByID(id string, epoch string) (string, string, bool) {
	p := ""
	if d := s.treeManager.GetDocument(id); d != nil && s.documentHasEpoch(d, epoch) {
		p = d.RelPath
	} else if item, _, ok := s.ResolveRedirect(id, epoch); ok && item.Type == wiki.TypeDocument {
		p = item.Path
	}
	if p == "" {
		return "", "", false
	}
	uuid := ""
	if meta := s.store.Meta(p); meta != nil {
		uuid = meta.UUID
	}
	return p, uuid, true
}

// reservationRedirects are the redirect entries of the reservations a move takes along. Caller
// holds s.mu and fsLock.
func (s *SyncServer) reservationRedirects(op *moveOp) []RedirectEntry {
	if s.reservations == nil {
		return nil
	}
	accountID := ""
	if op.user != nil {
		accountID = op.user.ID
	}
	now := time.Now().UTC()
	var entries []RedirectEntry
	for _, p := range s.reservations.ReservedBelow(op.oldRel) {
		entries = append(entries, RedirectEntry{Time: now, Type: wiki.TypeResource, OldPath: p, NewPath: op.mapPath(p), AccountID: accountID})
	}
	return entries
}
