package collab

import (
	"time"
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
	// StoreRenames stores what a run of the rename worker found out about records of a page, all
	// or none. It returns ErrRenameChanged when the paths of one changed since it was read.
	StoreRenames(records []RenameRecord) error
	// RenamedFrom reports whether a path is one a client's links in the page may point to
	// while an active rename record takes them to another path
	RenamedFrom(pageUUID string, relPath string) bool
	// HasRenameActor reports whether the page has an active rename record of one of the actors
	// that the worker still has to look at
	HasRenameActor(pageUUID string, actors []string) bool
	// RenamePages returns the pages with active rename records the worker still has to look at
	RenamePages() []string
	// HasRenameRecords reports whether a page has rename records, active or not
	HasRenameRecords(pageUUID string) bool
	// PageMoved notes that a page moved, with its heads at the move, for its rename records.
	// Caller holds s.mu and fsLock.
	PageMoved(pageUUID string, heads []string)
	// CopyRenameActor copies the rename records of an actor in a page to another actor of the
	// same subject: a transfer of an archived epoch writes its changes with a fresh actor
	CopyRenameActor(pageUUID string, from string, to string)
	// ItemID returns the id of the file on its way to a reserved path
	ItemID(relPath string) string
}

// SetReservations connects the reservations: moves take them along and the late fix leaves
// links to reserved paths alone. Call it before serving requests.
func (s *SyncServer) SetReservations(r Reservations) {
	s.reservations = r
	s.finishStartupMoves(s.startupMoves)
	s.startupMoves = nil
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

// DocumentByID returns the current path and the state uuid of the document with the id. ok is
// false if there is no such document. It takes neither s.mu nor fsLock.
func (s *SyncServer) DocumentByID(id string) (string, string, bool) {
	d := s.treeManager.GetDocument(id)
	if d == nil {
		return "", "", false
	}
	uuid := ""
	if meta := s.store.Meta(d.RelPath); meta != nil {
		uuid = meta.UUID
	}
	return d.RelPath, uuid, true
}
