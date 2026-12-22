// Package reservations holds the files that clients register before they send them, so people
// can add files while offline, see docs/offline-resources.md: the table in reservations.db, the
// partial files, the decision where an item goes, the chunked upload, the limits and expiry.
//
// The package knows the tree (wiki) and reaches the sync server through the Collab interface.
// Its mutex is the innermost lock of the backend (s.mu, fsLock, ds.mu, then this one): the
// methods that the tree manager and the sync server call while holding their locks
// (IsReserved, Blocks, ReservedBelow, Move) take only this mutex.
package reservations

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/collab"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/itemids"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"

	// pure Go SQLite driver, registers "sqlite"
	_ "modernc.org/sqlite"
)

// DatabaseFileName is the name of the reservations database in the state directory
const DatabaseFileName = "reservations.db"

// partsDir is the folder of the partial files in the state directory
const partsDir = "reservations"

// States of a reservation
const (
	StateRegistered = "registered"
	StateReceiving  = "receiving"
	StateDone       = "done"
	StateRejected   = "rejected"
	StateExpired    = "expired"
	StateCancelled  = "cancelled"
)

// Reasons of rejections, see docs/offline-resources.md section 13
const (
	ReasonTooLarge = "too-large"
	// ReasonInvalid is a malformed item: Field names the field. Nothing is stored.
	ReasonInvalid      = "invalid"
	ReasonQuota        = "quota"
	ReasonInvalidName  = "invalid-name"
	ReasonBlocked      = "blocked"
	ReasonPageDeleted  = "page-deleted"
	ReasonParentIsFile = "parent-is-file"
	ReasonForeignActor = "foreign-actor"
	ReasonHashMismatch = "hash-mismatch"
	// ReasonInvalidDocument is a page state that fails the checks of section 7
	ReasonInvalidDocument = "invalid-document"
	// ReasonPageRejected is a file whose pages were all rejected in the same call
	ReasonPageRejected = "page-rejected"
	// ReasonIDExists is an item whose reservation id is an item id the server has or had, or the
	// uuid of a document state, see docs/stable-ids.md section 7
	ReasonIDExists = "id-exists"
	// ReasonInternal is an item the server could not store; it is not stored, the client
	// registers it again
	ReasonInternal = "internal"
	// ReasonForeignReservation and ReasonChanged reject an item without changing the stored
	// reservation: its id belongs to another account, or it has bytes of another file
	ReasonForeignReservation = "foreign-reservation"
	ReasonChanged            = "changed"
)

// Reasons of conflicts (409) of PUT .../content/; rejections at completion use the reasons of
// rejections (parent-is-file, blocked, invalid-name)
const (
	ConflictChanged = "changed"
	ConflictOffset  = "offset"
	ConflictSize    = "size"
	ConflictState   = "state"
)

const (
	// MaxItems is the largest number of items of one registration
	MaxItems = 100
	// MaxDeclaredSize is the largest size a registration may declare at all (1 TiB); above
	// maxUploadBytes it is rejected too-large, above this the request is malformed
	MaxDeclaredSize = 1 << 40
	// MaxDocuments is the largest number of pages one item may name
	MaxDocuments = 100
	// MaxChunkBytes is the largest body of one PUT of file bytes
	MaxChunkBytes = 8 << 20
	// maxDeviceLength is the longest device name, in characters
	maxDeviceLength = 64
	// maxMimeTypeLength is the longest mime type a client may declare
	maxMimeTypeLength = 255
	// maxPathLength is the longest path of an item, in bytes
	maxPathLength = 4096
	// maxDocumentLinkLength is the longest page link of an item, its fields together in bytes
	maxDocumentLinkLength = 8192
	// maxFreeNameAttempts limits the search for a free name
	maxFreeNameAttempts = 1000

	// ListWindow is how long finished registrations stay in the list
	ListWindow = 24 * time.Hour
	// Retention is how long the table keeps finished registrations of files, so late retries
	// are answered
	Retention = 90 * 24 * time.Hour
	// PageRetention is how long it keeps finished registrations of pages and folders: as long
	// as their rename records are active. A late retry after that still finds the page by its
	// state, and a folder merges with the folder that is there.
	PageRetention = RenameRetention
	// cleanupInterval is how often registrations expire and old rows go
	cleanupInterval = time.Hour

	DefaultMaxUploadBytes  = 64 << 20
	DefaultMaxPendingBytes = 1 << 30
	DefaultMaxPending      = 500
	DefaultMaxPages        = 1000
	DefaultPendingDays     = 30
)

// uuidPattern is the canonical lowercase form of a UUID, as clients write it
var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// sha256Pattern is a SHA-256 in lowercase hex
var sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ValidReservationID reports whether id is a UUID in canonical lowercase form. A reservation id
// becomes a file name, so it is never used unchecked.
func ValidReservationID(id string) bool {
	return uuidPattern.MatchString(id)
}

// Config are the limits, see docs/offline-resources.md section 5
type Config struct {
	MaxUploadBytes  int64
	MaxPendingBytes int64
	MaxPending      int
	MaxPages        int
	PendingDays     int
}

func (c Config) withDefaults() Config {
	if c.MaxUploadBytes <= 0 {
		c.MaxUploadBytes = DefaultMaxUploadBytes
	}
	if c.MaxPendingBytes <= 0 {
		c.MaxPendingBytes = DefaultMaxPendingBytes
	}
	if c.MaxPending <= 0 {
		c.MaxPending = DefaultMaxPending
	}
	if c.MaxPages <= 0 {
		c.MaxPages = DefaultMaxPages
	}
	if c.PendingDays <= 0 {
		c.PendingDays = DefaultPendingDays
	}
	return c
}

// Collab is what the reservations need of the sync server
type Collab interface {
	// BindActor binds an unbound actor id to an account, collab.ErrForeignActor if it is
	// someone else's
	BindActor(actorID string, accountID string) error
	// ActorOwner returns the subject of an actor id, "" if unbound
	ActorOwner(actorID string) string
	// DocumentPathByUUID returns the current path of the page with the active state uuid. It
	// takes neither the lock of the sync server nor fsLock.
	DocumentPathByUUID(uuid string) (string, bool)
	// DocumentByID returns the current path and the state uuid of the page with the id
	DocumentByID(id string) (string, string, bool)
	// PathHistory says where the items that moved away from a path are now
	collab.PathHistory
	// ReservationsChanged sends reservations-changed (debounced)
	ReservationsChanged()
	// ScheduleRenames asks the rename worker to apply the rename records of a page
	ScheduleRenames(pageUUID string)

	// LockSync takes the lock of the sync server, which page registrations hold around fsLock,
	// and returns the function that releases it
	LockSync() func()
	// UUIDExists reports whether a document state with the uuid exists, active or deleted
	UUIDExists(uuid string) bool
	// StateByUUID returns the current path and the epoch of the active state with the uuid
	StateByUUID(uuid string) (string, string, bool)
	// PageBusyLocked reports whether a document is loaded at the path. Caller holds the lock
	// of the sync server.
	PageBusyLocked(relPath string) bool
	// AdoptLocked makes a client document the state of a new page at relPath for an account and
	// writes the file; it returns the new epoch. Caller holds the lock of the sync server and
	// fsLock.
	AdoptLocked(cd *collab.ClientDocument, uuid string, relPath string, accountID string, itemID string) (string, error)
	// RecoverAdoptionLocked finds the page an account registered with the uuid before, also when
	// its registration was not stored. Caller holds the lock of the sync server and fsLock.
	RecoverAdoptionLocked(uuid string, accountID string) (*collab.Adoption, bool, error)
	// FinishAdoption rewrites the links of an adopted page that landed in another folder and
	// runs the late fix on it. It takes the lock of the sync server.
	FinishAdoption(uuid string, requestedPath string)
}

// DocumentLink names a page that links to a registered file by its id, with the actor of the
// client in it
type DocumentLink struct {
	ID          string `json:"id,omitempty"`
	ActorID     string `json:"actorId"`
	Path        string `json:"path"`
	Destination string `json:"destination"`
	// CurrentPath is where the page was at the registration and PageUUID the uuid of its
	// state, set by the server
	CurrentPath string `json:"currentPath,omitempty"`
	PageUUID    string `json:"pageUuid,omitempty"`
	// inCall is true for a page registered in the same call, found after the pages are placed
	inCall bool
}

// Reservation is a registered item
type Reservation struct {
	ReservationID string
	// ItemID is the id of the item the registration creates (the reservation id) or joins: a
	// merged folder, the same file, a replaced file. Empty for a rejected registration and for a
	// done file that joined a file the registry did not know yet.
	ItemID    string
	AccountID string
	Type      string
	// RequestedPath is the path the client asked for
	RequestedPath string
	// Path is the final path, "" when the item was rejected before a path was decided
	Path      string
	State     string
	Reason    string
	Message   string
	SHA256    string
	Size      int64
	MimeType  string
	Received  int64
	Device    string
	Documents []DocumentLink
	Renamed   bool
	// Epoch and Heads are those of a page at its adoption
	Epoch string
	Heads []string
	// Mode is create or replace; Base is the sha256 of the version a replace replaces
	Mode string
	Base string
	// Outcome is what a replace does, see the Outcome constants; KeptBoth is the version that
	// was there when the server kept both
	Outcome   string
	KeptBoth  *KeptBoth
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Outcomes of a replace, see docs/offline-resources.md sections 12 and 14
const (
	// OutcomeReplace overwrites the file at Path, which had the base version when it was checked
	OutcomeReplace = "replace"
	// OutcomeKeptBoth stores the new version at a new path (beet-2.jpg): the file had changed
	OutcomeKeptBoth = "kept-both"
	// OutcomeRecreated stores the new version at the old path: the file had been deleted
	OutcomeRecreated = "recreated"
)

// KeptBoth is the version of a file that a replace did not overwrite because it had changed
type KeptBoth struct {
	// ID and Path are those of the file when the server decided
	ID      string    `json:"id"`
	Path    string    `json:"path"`
	SHA256  string    `json:"sha256"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"modtime"`
}

// pending reports whether the reservation is still on its way
func (r *Reservation) pending() bool {
	return r.State == StateRegistered || r.State == StateReceiving
}

// holdsPath reports whether the reservation reserves its path: a pending file that is new
// there. A replace of the file at its path reserves nothing, the file is there.
func (r *Reservation) holdsPath() bool {
	return r.pending() && (r.Mode != ModeReplace || r.Outcome != OutcomeReplace)
}

// counts reports whether the reservation counts towards the file limits of its account: pending
// files by number and size, rejected files only by number. Pages and folders have their own
// limit, see checkPages.
func (r *Reservation) counts() bool {
	return r.Type == wiki.TypeResource && (r.pending() || r.State == StateRejected && r.Reason != ReasonQuota)
}

// retention is how long the table keeps the reservation once it is finished
func (r *Reservation) retention() time.Duration {
	if r.Type != wiki.TypeResource {
		return PageRetention
	}
	return Retention
}

func (r *Reservation) clone() *Reservation {
	c := *r
	c.Documents = append([]DocumentLink(nil), r.Documents...)
	c.Heads = append([]string(nil), r.Heads...)
	if r.KeptBoth != nil {
		kb := *r.KeptBoth
		c.KeptBoth = &kb
	}
	return &c
}

// ErrorKind says how a request failed
type ErrorKind int

const (
	// KindInvalid is a malformed request (400)
	KindInvalid ErrorKind = iota
	// KindNotFound is an unknown reservation (404)
	KindNotFound
	// KindForbidden is a reservation of another account (403)
	KindForbidden
	// KindConflict is a request that does not fit the state of the reservation (409)
	KindConflict
	// KindHashMismatch is a file whose bytes do not have the registered sha256 (422)
	KindHashMismatch
)

// Error is a failed request
type Error struct {
	Kind    ErrorKind
	Reason  string
	Message string
	// Received is the number of bytes the server has, for conflicts of uploads
	Received int64
}

func (e *Error) Error() string {
	return e.Message
}

func invalid(format string, args ...any) *Error {
	return &Error{Kind: KindInvalid, Message: fmt.Sprintf(format, args...)}
}

// Manager is the table of reservations
type Manager struct {
	tm   *wiki.TreeManager
	sync Collab
	cfg  Config
	db   *sql.DB
	dir  string
	// now is the clock, replaced in tests
	now func() time.Time

	// mu guards items, reserved and renames, and the writes of the tables
	mu    sync.Mutex
	items map[string]*Reservation
	// renames are the rename records, see renames.go
	renames map[string]map[renameKey]*collab.RenameRecord
	// reserved maps the paths of pending reservations to their ids
	reserved map[string]string

	// uploads serialises the requests of one reservation
	uploads keyedMutex

	stop chan struct{}
	done chan struct{}
}

// migrations are applied in order; the schema version is PRAGMA user_version.
// Never change a released migration, only append new ones.
var migrations = []string{
	// 1: the registrations
	`
CREATE TABLE reservations (
	reservation_id TEXT PRIMARY KEY,
	account_id     TEXT NOT NULL,
	type           TEXT NOT NULL,
	requested_path TEXT NOT NULL,
	path           TEXT NOT NULL,
	state          TEXT NOT NULL,
	reason         TEXT NOT NULL DEFAULT '',
	message        TEXT NOT NULL DEFAULT '',
	sha256         TEXT NOT NULL DEFAULT '',
	size           INTEGER NOT NULL DEFAULT 0,
	mime_type      TEXT NOT NULL DEFAULT '',
	received       INTEGER NOT NULL DEFAULT 0,
	device         TEXT NOT NULL DEFAULT '',
	documents      TEXT NOT NULL DEFAULT '[]',
	renamed        INTEGER NOT NULL DEFAULT 0,
	created_at     INTEGER NOT NULL,
	updated_at     INTEGER NOT NULL
);
`,
	// 2: the rename records
	`
CREATE TABLE rename_records (
	page_uuid       TEXT NOT NULL,
	reservation_id  TEXT NOT NULL,
	actor_id        TEXT NOT NULL,
	page_path       TEXT NOT NULL DEFAULT '',
	page_moved      INTEGER NOT NULL DEFAULT 0,
	page_path_heads TEXT NOT NULL DEFAULT '[]',
	from_paths      TEXT NOT NULL DEFAULT '[]',
	earlier_paths   TEXT NOT NULL DEFAULT '[]',
	final_path      TEXT NOT NULL,
	heads           TEXT NOT NULL DEFAULT '[]',
	ranges          TEXT NOT NULL DEFAULT '[]',
	PRIMARY KEY (page_uuid, reservation_id, actor_id)
);
`,
	// 3: the epoch and heads of adopted pages
	`
ALTER TABLE reservations ADD COLUMN epoch TEXT NOT NULL DEFAULT '';
ALTER TABLE reservations ADD COLUMN heads TEXT NOT NULL DEFAULT '[]';
`,
	// 4: replacing files
	`
ALTER TABLE reservations ADD COLUMN mode TEXT NOT NULL DEFAULT 'create';
ALTER TABLE reservations ADD COLUMN base TEXT NOT NULL DEFAULT '';
ALTER TABLE reservations ADD COLUMN outcome TEXT NOT NULL DEFAULT '';
ALTER TABLE reservations ADD COLUMN kept_both TEXT NOT NULL DEFAULT '';
`,
	// 5: the item id, see docs/stable-ids.md section 7; filled for older rows by backfillItemIDs
	`
ALTER TABLE reservations ADD COLUMN item_id TEXT NOT NULL DEFAULT '';
`,
	// 6: the markers of the rename records, see docs/offline-resources.md section 8. The records of
	// an older server have none: the worker makes them in its next run.
	`
ALTER TABLE rename_records ADD COLUMN markers TEXT NOT NULL DEFAULT '[]';
ALTER TABLE rename_records ADD COLUMN pending TEXT NOT NULL DEFAULT 'null';
`,
}

// Open opens (and creates) the reservations of the state directory and cleans up what a crash
// left behind
func Open(stateDir string, tm *wiki.TreeManager, sync Collab, cfg Config) (*Manager, error) {
	return open(stateDir, tm, sync, cfg, time.Now)
}

func open(stateDir string, tm *wiki.TreeManager, sync Collab, cfg Config, now func() time.Time) (*Manager, error) {
	dir := filepath.Join(stateDir, partsDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	dbPath := filepath.Join(stateDir, DatabaseFileName)
	f, err := os.OpenFile(dbPath, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	_ = f.Close()
	q := url.Values{}
	for _, p := range []string{"journal_mode(WAL)", "synchronous(NORMAL)", "busy_timeout(5000)"} {
		q.Add("_pragma", p)
	}
	q.Set("_txlock", "immediate")
	db, err := sql.Open("sqlite", "file:"+dbPath+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	if err = migrate(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("%s: %w", dbPath, err)
	}
	m := &Manager{
		tm:       tm,
		sync:     sync,
		cfg:      cfg.withDefaults(),
		db:       db,
		dir:      dir,
		now:      now,
		items:    map[string]*Reservation{},
		reserved: map[string]string{},
		renames:  map[string]map[renameKey]*collab.RenameRecord{},
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
	if err = m.load(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("%s: %w", dbPath, err)
	}
	if err = m.loadRenames(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("%s: %w", dbPath, err)
	}
	m.backfillItemIDs()
	m.cleanupParts()
	go m.worker()
	return m, nil
}

func migrate(db *sql.DB) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var version int
	if err = tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version > len(migrations) {
		return fmt.Errorf("the database has schema version %d, this backend knows only %d: it was used by a newer version", version, len(migrations))
	}
	if version == len(migrations) {
		return nil
	}
	for i := version; i < len(migrations); i++ {
		if _, err = tx.ExecContext(ctx, migrations[i]); err != nil {
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
	}
	if _, err = tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", len(migrations))); err != nil {
		return err
	}
	return tx.Commit()
}

// load reads the table into memory
func (m *Manager) load() error {
	rows, err := m.db.Query(`SELECT reservation_id, account_id, type, requested_path, path, state, reason, message,
		sha256, size, mime_type, received, device, documents, renamed, epoch, heads, mode, base, outcome, kept_both,
		item_id, created_at, updated_at FROM reservations`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		r := &Reservation{}
		var documents, heads, keptBoth string
		var renamed int
		var created, updated int64
		if err = rows.Scan(&r.ReservationID, &r.AccountID, &r.Type, &r.RequestedPath, &r.Path, &r.State, &r.Reason, &r.Message,
			&r.SHA256, &r.Size, &r.MimeType, &r.Received, &r.Device, &documents, &renamed, &r.Epoch, &heads,
			&r.Mode, &r.Base, &r.Outcome, &keptBoth, &r.ItemID, &created, &updated); err != nil {
			return err
		}
		if err = json.Unmarshal([]byte(documents), &r.Documents); err != nil {
			log.Printf("Reservation %s: the pages it names cannot be read: %v", r.ReservationID, err)
		}
		if err = json.Unmarshal([]byte(heads), &r.Heads); err != nil {
			log.Printf("Reservation %s: the heads of its page cannot be read: %v", r.ReservationID, err)
		}
		if keptBoth != "" {
			if err = json.Unmarshal([]byte(keptBoth), &r.KeptBoth); err != nil {
				log.Printf("Reservation %s: the version it kept cannot be read: %v", r.ReservationID, err)
			}
		}
		r.Renamed = renamed != 0
		r.CreatedAt, r.UpdatedAt = time.UnixMilli(created).UTC(), time.UnixMilli(updated).UTC()
		m.items[r.ReservationID] = r
		if r.holdsPath() {
			m.reserved[r.Path] = r.ReservationID
		}
	}
	return rows.Err()
}

// saveLocked writes a reservation into the table and memory. Caller holds mu.
func (m *Manager) saveLocked(r *Reservation) error {
	documents, err := json.Marshal(r.Documents)
	if err != nil {
		return err
	}
	if r.Documents == nil {
		documents = []byte("[]")
	}
	heads, err := json.Marshal(r.Heads)
	if err != nil {
		return err
	}
	if r.Heads == nil {
		heads = []byte("[]")
	}
	renamed := 0
	if r.Renamed {
		renamed = 1
	}
	keptBoth := ""
	if r.KeptBoth != nil {
		data, err := json.Marshal(r.KeptBoth)
		if err != nil {
			return err
		}
		keptBoth = string(data)
	}
	mode := r.Mode
	if mode == "" {
		mode = ModeCreate
	}
	if _, err = m.db.Exec(`INSERT OR REPLACE INTO reservations (reservation_id, account_id, type, requested_path, path, state,
		reason, message, sha256, size, mime_type, received, device, documents, renamed, epoch, heads, mode, base, outcome,
		kept_both, item_id, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ReservationID, r.AccountID, r.Type, r.RequestedPath, r.Path, r.State, r.Reason, r.Message, r.SHA256, r.Size,
		r.MimeType, r.Received, r.Device, string(documents), renamed, r.Epoch, string(heads), mode, r.Base, r.Outcome,
		keptBoth, r.ItemID, r.CreatedAt.UnixMilli(), r.UpdatedAt.UnixMilli()); err != nil {
		return err
	}
	if old := m.items[r.ReservationID]; old != nil && old.holdsPath() && m.reserved[old.Path] == r.ReservationID {
		delete(m.reserved, old.Path)
	}
	m.items[r.ReservationID] = r
	if r.holdsPath() {
		m.reserved[r.Path] = r.ReservationID
	}
	return nil
}

// deleteLocked removes a reservation from the table and memory. Caller holds mu.
func (m *Manager) deleteLocked(id string) error {
	if _, err := m.db.Exec(`DELETE FROM reservations WHERE reservation_id = ?`, id); err != nil {
		return err
	}
	if old := m.items[id]; old != nil && old.holdsPath() && m.reserved[old.Path] == id {
		delete(m.reserved, old.Path)
	}
	delete(m.items, id)
	return nil
}

// get returns a copy of a reservation, nil if there is none
func (m *Manager) get(id string) *Reservation {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r := m.items[id]; r != nil {
		return r.clone()
	}
	return nil
}

// partFile is the file of the bytes received so far
func (m *Manager) partFile(id string) (string, error) {
	return wiki.Within(m.dir, id+".part")
}

// removePart deletes the received bytes of a reservation
func (m *Manager) removePart(id string) {
	part, err := m.partFile(id)
	if err != nil {
		log.Printf("Unable to delete the partial file of reservation %s: %v", id, err)
		return
	}
	if err := os.Remove(part); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("Unable to delete the partial file of reservation %s: %v", id, err)
	}
}

// Close stops the cleanup and closes the database
func (m *Manager) Close() {
	select {
	case <-m.stop:
		return
	default:
	}
	close(m.stop)
	<-m.done
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.db.Close(); err != nil {
		log.Printf("Unable to close the reservations database: %v", err)
	}
}

// IsReserved reports whether a file is on its way to the path
func (m *Manager) IsReserved(relPath string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.reserved[relPath]
	return ok
}

// ReservedFor reports whether something new may not be created at the path: nothing at a
// reserved path, and no file or page where a reserved file needs its folder. A folder there is
// fine. It is the ReservedPaths hook of the tree manager.
func (m *Manager) ReservedFor(relPath string, folder bool) bool {
	if folder {
		return m.IsReserved(relPath)
	}
	return m.Blocks(relPath)
}

// Blocks reports whether the path is reserved or a reservation lies below it: nothing else may
// be created or moved there
func (m *Manager) Blocks(relPath string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.blocksLocked(relPath, "")
}

// blocksLocked is Blocks, ignoring the reservation except. Caller holds mu.
func (m *Manager) blocksLocked(relPath string, except string) bool {
	for p, id := range m.reserved {
		if id != except && wiki.IsInside(p, relPath) {
			return true
		}
	}
	return false
}

// blocks is blocksLocked with mu taken
func (m *Manager) blocks(relPath string, except string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.blocksLocked(relPath, except)
}

// reservedBy reports whether another reservation than except is pending for exactly the path
func (m *Manager) reservedBy(relPath string, except string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.reserved[relPath]
	return ok && id != except
}

// ReservedBelow returns the reserved paths at or below dir, sorted
func (m *Manager) ReservedBelow(dir string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for p := range m.reserved {
		if wiki.IsInside(p, dir) {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// ReservedState returns the state of the pending reservation of the path
func (m *Manager) ReservedState(relPath string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.reserved[relPath]
	if !ok {
		return "", false
	}
	return m.items[id].State, true
}

// Move moves the reservations at or below oldRel to newRel, with the move of a folder. Caller
// holds the lock of the sync server and fsLock.
func (m *Manager) Move(oldRel string, newRel string) {
	m.mu.Lock()
	changed := false
	for _, r := range m.items {
		p, ok := wiki.MovePath(r.Path, oldRel, newRel)
		if !ok || r.Path == "" {
			continue
		}
		moved := r.clone()
		moved.Path = p
		if err := m.saveLocked(moved); err != nil {
			log.Printf("Unable to move reservation %s to %s: %v", r.ReservationID, p, err)
			continue
		}
		changed = changed || moved.pending()
	}
	pages := m.moveRenamesLocked(oldRel, newRel)
	m.mu.Unlock()
	if changed {
		m.sync.ReservationsChanged()
	}
	m.schedule(pages)
}

// idAt returns the id of the item at a path in the item registry, "" if there is none
func (m *Manager) idAt(relPath string) string {
	if relPath == "" {
		return ""
	}
	id, _ := m.tm.Registry().IDAt(relPath)
	return id
}

// ItemID returns the id of the file on its way to a reserved path, "" if no file is
func (m *Manager) ItemID(relPath string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if id, ok := m.reserved[relPath]; ok {
		return m.items[id].ItemID
	}
	return ""
}

// backfillItemIDs gives the rows of a backend before the item ids theirs: the id of the item at
// the path, or for a pending file its reservation id
func (m *Manager) backfillItemIDs() {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, r := range m.items {
		if r.ItemID != "" || r.State == StateRejected || r.Path == "" {
			continue
		}
		c := r.clone()
		switch {
		case c.pending() && c.Outcome != OutcomeReplace:
			c.ItemID = c.ReservationID
		case c.Type == wiki.TypeDocument:
			// without its state, nothing says which page it is: another one may be at the path
			if p, _, ok := m.sync.StateByUUID(c.ReservationID); ok {
				c.ItemID = m.idAt(p)
			}
		default:
			c.ItemID = m.idAt(c.Path)
		}
		if c.ItemID == "" {
			continue
		}
		if err := m.saveLocked(c); err != nil {
			log.Printf("Unable to store the item id of reservation %s: %v", c.ReservationID, err)
			continue
		}
		n++
	}
	if n > 0 {
		log.Printf("Gave %d reservations their item ids", n)
	}
}

// ItemIDHints returns the item ids of the done reservations of a state directory by their final
// path, for --rebuild-item-ids (docs/stable-ids.md section 6). Pages are left out: their
// Automerge states hold their ids.
func ItemIDHints(stateDir string) ([]itemids.ReservationHint, error) {
	dbPath := filepath.Join(stateDir, DatabaseFileName)
	if _, err := os.Stat(dbPath); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	db, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	var version int
	if err = db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return nil, err
	}
	if version < 5 {
		// no item ids yet: the path hashes are the ids
		return nil, nil
	}
	// oldest first: the newest registration of a path wins
	rows, err := db.Query("SELECT path, item_id FROM reservations WHERE state = ? AND type != ? AND item_id != '' AND path != '' ORDER BY updated_at",
		StateDone, wiki.TypeDocument)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []itemids.ReservationHint
	for rows.Next() {
		var h itemids.ReservationHint
		if err = rows.Scan(&h.Path, &h.ItemID); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// ExpiresAt returns when a pending reservation expires without activity, the zero time for
// others
func (m *Manager) ExpiresAt(r *Reservation) time.Time {
	if !r.pending() && r.State != StateRejected {
		return time.Time{}
	}
	return r.UpdatedAt.Add(m.pendingFor())
}

func (m *Manager) pendingFor() time.Duration {
	return time.Duration(m.cfg.PendingDays) * 24 * time.Hour
}

// List returns the file registrations that are not finished and those that finished in the
// last 24 hours, oldest first
func (m *Manager) List() []*Reservation {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []*Reservation{}
	for _, r := range m.items {
		if r.Type != wiki.TypeResource {
			continue
		}
		if r.pending() || r.State == StateRejected || now.Sub(r.UpdatedAt) < ListWindow {
			out = append(out, r.clone())
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ReservationID < out[j].ReservationID
	})
	return out
}

// Received returns the number of bytes received of a reservation, for its uploader or an admin
// (like Cancel); ok is false for an unknown reservation
func (m *Manager) Received(accountID string, admin bool, id string) (received int64, ok bool, err error) {
	r := m.get(id)
	if r == nil {
		return 0, false, nil
	}
	if r.AccountID != accountID && !admin {
		return 0, true, foreignReservation()
	}
	return r.Received, true, nil
}

// foreignReservation is the error for a reservation of another account: the client stages its
// file again with a new reservationId, see docs/offline-resources.md section 5
func foreignReservation() *Error {
	return &Error{Kind: KindForbidden, Reason: ReasonForeignReservation, Message: "the reservation belongs to another account"}
}

// Cancel gives up a file: the reservation and the received bytes are dropped. The uploader or an
// admin may cancel. Another account may cancel a pending file when it gives the file's sha256
// (sha, "" for none), which only a device that has the file knows: a device that discards the
// staged files of another account, see docs/offline-resources.md section 16. An unknown or
// finished reservation is no error.
func (m *Manager) Cancel(accountID string, admin bool, id string, sha string) error {
	if !ValidReservationID(id) {
		return invalid("the reservation id must be a UUID in lowercase canonical form")
	}
	if sha != "" && !sha256Pattern.MatchString(sha) {
		return invalid("sha256 must be 64 lowercase hex digits")
	}
	unlock := m.uploads.lock(id)
	defer unlock()
	m.mu.Lock()
	r := m.items[id]
	if r == nil || !r.pending() && r.State != StateRejected {
		m.mu.Unlock()
		return nil
	}
	byFile := false
	if r.AccountID != accountID && !admin {
		// the hashes are compared in constant time: the answer tells nothing about the sha256
		byFile = sha != "" && r.pending() && r.Type == wiki.TypeResource &&
			subtle.ConstantTimeCompare([]byte(sha), []byte(r.SHA256)) == 1
		if !byFile {
			m.mu.Unlock()
			return &Error{Kind: KindForbidden, Reason: ReasonForeignReservation,
				Message: "only the uploader, an admin or a device with the file may cancel this upload"}
		}
	}
	c := r.clone()
	c.State, c.UpdatedAt = StateCancelled, m.now().UTC()
	err := m.saveLocked(c)
	m.mu.Unlock()
	if err != nil {
		return err
	}
	if byFile {
		log.Printf("Reservation %s of account %s was cancelled by account %s, which has the file", id, r.AccountID, accountID)
	}
	m.removePart(id)
	m.sync.ReservationsChanged()
	return nil
}

// worker expires registrations and removes old rows
func (m *Manager) worker() {
	defer close(m.done)
	m.cleanup()
	ticker := time.NewTicker(cleanupInterval)
	defer ticker.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-ticker.C:
			m.cleanup()
		}
	}
}

// cleanup expires the registrations without activity for pendingDays and removes the rows that
// finished longer than the retention ago
func (m *Manager) cleanup() {
	now := m.now().UTC()
	var expired []string
	m.mu.Lock()
	for id, r := range m.items {
		switch {
		case (r.pending() || r.State == StateRejected) && now.Sub(r.UpdatedAt) >= m.pendingFor():
			e := r.clone()
			e.State, e.UpdatedAt = StateExpired, now
			if err := m.saveLocked(e); err != nil {
				log.Printf("Unable to expire reservation %s: %v", id, err)
				continue
			}
			expired = append(expired, id)
		case !r.pending() && r.State != StateRejected && now.Sub(r.UpdatedAt) >= r.retention():
			if err := m.deleteLocked(id); err != nil {
				log.Printf("Unable to remove reservation %s: %v", id, err)
			}
		}
	}
	m.cleanupRenamesLocked()
	m.mu.Unlock()
	for _, id := range expired {
		m.removePart(id)
	}
	if len(expired) > 0 {
		log.Printf("%d file registrations expired", len(expired))
		m.sync.ReservationsChanged()
	}
}

// cleanupParts deletes partial files without a pending registration and makes the received
// bytes of the registrations match their partial files, after a crash
func (m *Manager) cleanupParts() {
	entries, err := os.ReadDir(m.dir)
	if err != nil {
		log.Printf("Unable to read %s: %v", m.dir, err)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".part")
		if r := m.items[id]; ok && r != nil && r.pending() {
			continue
		}
		if err = os.Remove(filepath.Join(m.dir, e.Name())); err != nil {
			log.Printf("Unable to delete %s: %v", e.Name(), err)
		}
	}
	for id, r := range m.items {
		if !r.pending() {
			continue
		}
		var size int64
		part, err := m.partFile(id)
		if err == nil {
			var info os.FileInfo
			if info, err = os.Stat(part); err == nil {
				size = info.Size()
			}
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("Unable to read the partial file of reservation %s: %v", id, err)
		}
		received := min(size, r.Received)
		if size > received {
			if err := os.Truncate(part, received); err != nil {
				log.Printf("Unable to truncate the partial file of reservation %s: %v", id, err)
				received = 0
				m.removePart(id)
			}
		}
		if received == r.Received {
			continue
		}
		c := r.clone()
		c.Received = received
		if received == 0 {
			c.State = StateRegistered
		}
		if err := m.saveLocked(c); err != nil {
			log.Printf("Unable to reset reservation %s: %v", id, err)
		}
	}
}

// keyedMutex is a mutex per key
type keyedMutex struct {
	mu    sync.Mutex
	locks map[string]*keyedLock
}

type keyedLock struct {
	mu    sync.Mutex
	users int
}

// lock locks the key and returns the unlock function
func (k *keyedMutex) lock(key string) func() {
	k.mu.Lock()
	if k.locks == nil {
		k.locks = map[string]*keyedLock{}
	}
	l := k.locks[key]
	if l == nil {
		l = &keyedLock{}
		k.locks[key] = l
	}
	l.users++
	k.mu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		k.mu.Lock()
		l.users--
		if l.users == 0 {
			delete(k.locks, key)
		}
		k.mu.Unlock()
	}
}

// splitName splits a file name into stem and extension: "beet.jpg" is "beet" and ".jpg"
func splitName(name string) (string, string) {
	ext := path.Ext(name)
	if ext == name {
		return name, ""
	}
	return strings.TrimSuffix(name, ext), ext
}
