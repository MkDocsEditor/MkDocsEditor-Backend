// Package itemids is the item registry: the stable id of every section, document and resource
// of the docs folder, see docs/stable-ids.md. It owns <stateDir>/items.db and keeps the rows
// that are not deleted in memory.
//
// The package knows paths relative to the docs folder, item types and account ids, nothing
// about the tree, HTTP or Automerge. Its mutex is the innermost lock of the backend: nothing is
// called out while it is held.
package itemids

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/metrics"
	"github.com/OneOfOne/xxhash"
	"github.com/google/uuid"

	// pure Go SQLite driver, registers "sqlite"
	_ "modernc.org/sqlite"
)

const (
	// DatabaseFileName is the name of the registry in the state directory
	DatabaseFileName = "items.db"
	// MigratedMarker is written once the registry was seeded. A missing database next to it
	// is a lost registry.
	MigratedMarker = "items.migrated"

	// RootID is the id of the root section, forever
	RootID = "root"

	// item types, the same strings as those of the tree
	TypeSection  = "section"
	TypeDocument = "document"
	TypeResource = "resource"

	// states of a row
	StateLive    = "live"
	StateMissing = "missing"
	StateDeleted = "deleted"

	// origins of a row
	OriginLegacy      = "legacy"
	OriginServer      = "server"
	OriginReservation = "reservation"
	OriginExternal    = "external"

	// causes of a path_history row
	CauseMove     = "move"
	CauseExternal = "external"
	CauseMigrated = "migrated"

	// kinds of pending operations
	OpCreate = "create"
	OpMove   = "move"
	OpDelete = "delete"

	// MissingGrace is how long a vanished item stays a candidate before it becomes a tombstone
	MissingGrace = 10 * time.Minute
)

var (
	// ErrIDExists is returned by BeginCreate for an id the registry has or had
	ErrIDExists = errors.New("the item id exists or existed")
	// ErrLost is returned by Open when items.db is missing although the registry was seeded
	ErrLost = errors.New("the item registry items.db is missing, but " + MigratedMarker + " says it existed: restore it from a backup or start once with --rebuild-item-ids")
)

// migrations are applied in order; the schema version is PRAGMA user_version.
// Never change a released migration, only append new ones.
var migrations = []string{
	// 1: items, the operations of the server and the path history
	`
CREATE TABLE items (
	id            TEXT PRIMARY KEY,
	type          TEXT NOT NULL,
	path          TEXT NOT NULL,
	state         TEXT NOT NULL,
	origin        TEXT NOT NULL,
	account_id    TEXT NOT NULL DEFAULT '',
	dev           INTEGER NOT NULL DEFAULT 0,
	inode         INTEGER NOT NULL DEFAULT 0,
	size          INTEGER NOT NULL DEFAULT 0,
	mtime_ns      INTEGER NOT NULL DEFAULT 0,
	sha256        TEXT NOT NULL DEFAULT '',
	created_at    INTEGER NOT NULL,
	missing_since INTEGER NOT NULL DEFAULT 0,
	deleted_at    INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX items_live_path ON items(path) WHERE state = 'live';
CREATE INDEX items_path ON items(path);

CREATE TABLE pending_ops (
	op_id      INTEGER PRIMARY KEY AUTOINCREMENT,
	kind       TEXT NOT NULL,
	type       TEXT NOT NULL,
	id         TEXT NOT NULL DEFAULT '',
	old_path   TEXT NOT NULL DEFAULT '',
	new_path   TEXT NOT NULL DEFAULT '',
	account_id TEXT NOT NULL DEFAULT '',
	origin     TEXT NOT NULL DEFAULT '',
	applied    INTEGER NOT NULL DEFAULT 0,
	made_row   INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL
);

CREATE TABLE path_history (
	id         TEXT NOT NULL,
	type       TEXT NOT NULL,
	old_path   TEXT NOT NULL,
	new_path   TEXT NOT NULL,
	time       INTEGER NOT NULL,
	account_id TEXT NOT NULL DEFAULT '',
	cause      TEXT NOT NULL,
	op_id      INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX path_history_old ON path_history(old_path, time);
CREATE INDEX path_history_op ON path_history(op_id) WHERE op_id != 0;
`,
}

// Entry is an item a tree build found: its path relative to the docs folder ("" for the root)
// and its type
type Entry struct {
	Path string
	Type string
}

// Move is a move of the server that the first build after a restart applied: the rest of it
// (the Automerge states, the reservations) has to be lined up, see docs/stable-ids.md section 6
type Move struct {
	Type    string
	OldPath string
	NewPath string
}

// row is a row of items
type row struct {
	id           string
	typ          string
	path         string
	state        string
	origin       string
	accountID    string
	createdAt    int64
	missingSince int64
	deletedAt    int64
}

// historyRow is a row of path_history
type historyRow struct {
	id        string
	typ       string
	oldPath   string
	newPath   string
	time      int64
	accountID string
	cause     string
	opID      int64
}

// movedRow is a row an applied move changed
type movedRow struct {
	id   string
	from string
	to   string
}

// Op is a change the server makes to the docs folder, announced before the disk is touched,
// see docs/stable-ids.md section 4. Begin* writes it, the operation ends it with Finish, Done
// or Cancel, whatever the outcome.
type Op struct {
	id        int64
	Kind      string
	Type      string
	ItemID    string
	OldPath   string
	NewPath   string
	AccountID string
	Origin    string
	created   time.Time
	applied   bool
	ended     bool
	// moved are the rows an applied move changed; madeRow is true when an applied create
	// made a new row
	moved   []movedRow
	madeRow bool
}

// Registry maps the ids of items to their paths
type Registry struct {
	dir string
	db  *sql.DB
	now func() time.Time

	mu sync.Mutex
	// rows holds the live and missing rows by id, atPath the same rows by path (at most one
	// per path: a missing row becomes a tombstone when something else takes its path)
	rows   map[string]*row
	atPath map[string]*row
	// ops are the pending operations of the server, by op id
	ops map[int64]*Op
	// startup is true until the first Reconcile, which applies or drops every op
	startup      bool
	startupMoves []Move
	// pending are the rows and history rows not written yet; dropHistory the ops whose
	// history rows must be deleted; opStates the applied flags of ops and dropOps the ended ops,
	// written in the same transaction as the rows
	pending        map[string]*row
	pendingHistory []historyRow
	dropHistory    []int64
	opStates       map[int64]*Op
	dropOps        []int64
	needsSeed      bool
	// hasHistory is true once anything moved
	hasHistory bool
}

// NewID returns a new item id: a random UUID in canonical lower case
func NewID() string {
	return uuid.NewString()
}

// LegacyID is the id items had before the registry: the xxhash64 of the absolute path as a
// decimal string, "root" for the docs folder. Only the migration and the rebuild use it.
func LegacyID(docsRoot string, relPath string) string {
	if relPath == "" {
		return RootID
	}
	abs := filepath.Join(filepath.Clean(docsRoot), filepath.FromSlash(relPath))
	return strconv.FormatUint(xxhash.ChecksumString64(abs), 10)
}

// IsInside reports whether p is dir or lies below it ("" is the docs folder)
func IsInside(p string, dir string) bool {
	return dir == "" || p == dir || strings.HasPrefix(p, dir+"/")
}

// movePath maps p from below oldDir to below newDir
func movePath(p string, oldDir string, newDir string) (string, bool) {
	if p == oldDir {
		return newDir, true
	}
	if rest, ok := strings.CutPrefix(p, oldDir+"/"); ok {
		return path.Join(newDir, rest), true
	}
	return p, false
}

// PrepareRebuild moves items.db aside and removes the marker, so the next Open starts a new
// registry that is seeded as a rebuild (--rebuild-item-ids)
func PrepareRebuild(stateDir string) error {
	suffix := ".before-rebuild-" + time.Now().UTC().Format("20060102T150405Z")
	dbPath := filepath.Join(stateDir, DatabaseFileName)
	for _, ext := range []string{"", "-wal", "-shm"} {
		if err := os.Rename(dbPath+ext, dbPath+suffix+ext); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := os.Remove(filepath.Join(stateDir, MigratedMarker)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Open opens the registry of the state directory. A missing database is created and must be
// seeded (NeedsSeed); a missing one next to the marker is ErrLost. A database that cannot be
// opened or read is an error: the server must not start then.
func Open(stateDir string) (*Registry, error) {
	return open(stateDir, time.Now)
}

func open(stateDir string, now func() time.Time) (*Registry, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	dbPath := filepath.Join(stateDir, DatabaseFileName)
	_, statErr := os.Stat(dbPath)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return nil, statErr
	}
	markerExists := fileExists(filepath.Join(stateDir, MigratedMarker))
	if errors.Is(statErr, os.ErrNotExist) && markerExists {
		return nil, ErrLost
	}
	f, err := os.OpenFile(dbPath, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	_ = f.Close()

	q := url.Values{}
	// FULL: a committed id must survive a power loss, the files it names are written durably too
	for _, p := range []string{"journal_mode(WAL)", "synchronous(FULL)", "busy_timeout(5000)"} {
		q.Add("_pragma", p)
	}
	q.Set("_txlock", "immediate")
	db, err := sql.Open("sqlite", "file:"+dbPath+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	r := &Registry{dir: stateDir, db: db, now: now, rows: map[string]*row{}, atPath: map[string]*row{},
		ops: map[int64]*Op{}, startup: true, pending: map[string]*row{}, opStates: map[int64]*Op{}, needsSeed: !markerExists}
	var version int
	if err = db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("%s: %w", dbPath, err)
	}
	if version == 0 && markerExists {
		// an empty file where the seeded registry was
		_ = db.Close()
		return nil, ErrLost
	}
	if err = migrate(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("%s: %w", dbPath, err)
	}
	if err = r.load(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("%s: %w", dbPath, err)
	}
	return r, nil
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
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

// load reads the live and missing rows and the pending operations
func (r *Registry) load() error {
	rows, err := r.db.Query("SELECT id, type, path, state, origin, account_id, created_at, missing_since, deleted_at FROM items WHERE state != ?", StateDeleted)
	if err != nil {
		return err
	}
	for rows.Next() {
		w := &row{}
		if err = rows.Scan(&w.id, &w.typ, &w.path, &w.state, &w.origin, &w.accountID, &w.createdAt, &w.missingSince, &w.deletedAt); err != nil {
			_ = rows.Close()
			return err
		}
		r.rows[w.id] = w
		if other := r.atPath[w.path]; other == nil || w.state == StateLive {
			r.atPath[w.path] = w
		}
	}
	if err = rows.Close(); err != nil {
		return err
	}
	var n int
	if err = r.db.QueryRow("SELECT COUNT(*) FROM (SELECT 1 FROM path_history LIMIT 1)").Scan(&n); err != nil {
		return err
	}
	r.hasHistory = n > 0
	ops, err := r.db.Query("SELECT op_id, kind, type, id, old_path, new_path, account_id, origin, applied, made_row, created_at FROM pending_ops")
	if err != nil {
		return err
	}
	defer func() { _ = ops.Close() }()
	for ops.Next() {
		op := &Op{}
		var applied, madeRow int
		var created int64
		if err = ops.Scan(&op.id, &op.Kind, &op.Type, &op.ItemID, &op.OldPath, &op.NewPath, &op.AccountID, &op.Origin, &applied, &madeRow, &created); err != nil {
			return err
		}
		op.applied, op.madeRow, op.created = applied != 0, madeRow != 0, time.UnixMilli(created)
		r.ops[op.id] = op
	}
	return ops.Err()
}

// Close closes the database
func (r *Registry) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.flushLocked()
	return r.db.Close()
}

// NeedsSeed reports whether the registry is new and has to be seeded before the first build
func (r *Registry) NeedsSeed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.needsSeed
}

// Path returns the path and type of a live item
func (r *Registry) Path(id string) (relPath string, itemType string, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if w := r.rows[id]; w != nil && w.state == StateLive {
		return w.path, w.typ, true
	}
	return "", "", false
}

// IDAt returns the id of the live item at a path
func (r *Registry) IDAt(relPath string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if w := r.atPath[relPath]; w != nil && w.state == StateLive {
		return w.id, true
	}
	return "", false
}

// Item is what the registry knows of an id
type Item struct {
	Type      string
	Path      string
	State     string
	Origin    string
	AccountID string
}

// Item returns the row of an id in any state, ok false if the id is unknown. An error is a
// database that cannot be read: the id is neither known nor free.
func (r *Registry) Item(id string) (Item, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	w, err := r.lookupRowLocked(id)
	if err != nil || w == nil {
		return Item{}, false, err
	}
	return Item{Type: w.typ, Path: w.path, State: w.state, Origin: w.origin, AccountID: w.accountID}, true, nil
}

// Exists reports whether an id is in the registry: live, missing or deleted
func (r *Registry) Exists(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.existsLocked(id)
}

// existsLocked is Exists. Caller holds mu.
func (r *Registry) existsLocked(id string) bool {
	if r.rows[id] != nil || r.pending[id] != nil {
		return true
	}
	var n int
	if err := r.db.QueryRow("SELECT COUNT(*) FROM items WHERE id = ?", id).Scan(&n); err != nil {
		log.Printf("Unable to look up the item id %s: %v", id, err)
		// an id that cannot be checked counts as taken
		return true
	}
	return n > 0
}

// Origin returns the origin and the account of an id in the registry, ok false if it is unknown
func (r *Registry) Origin(id string) (origin string, accountID string, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if w := r.rows[id]; w != nil {
		return w.origin, w.accountID, true
	}
	if w := r.pending[id]; w != nil {
		return w.origin, w.accountID, true
	}
	err := r.db.QueryRow("SELECT origin, account_id FROM items WHERE id = ?", id).Scan(&origin, &accountID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false
	}
	if err != nil {
		log.Printf("Unable to look up the item id %s: %v", id, err)
		return "", "", false
	}
	return origin, accountID, true
}

// HasHistory reports whether any item ever moved
func (r *Registry) HasHistory() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.hasHistory || len(r.pendingHistory) > 0
}

// MovedFrom returns the ids of the items that moved away from oldPath, newest first
func (r *Registry) MovedFrom(oldPath string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	type hit struct {
		id   string
		time int64
	}
	var hits []hit
	for _, h := range r.pendingHistory {
		if h.oldPath == oldPath {
			hits = append(hits, hit{h.id, h.time})
		}
	}
	rows, err := r.db.Query("SELECT id, time FROM path_history WHERE old_path = ?", oldPath)
	if err != nil {
		log.Printf("Unable to read the path history of %s: %v", oldPath, err)
	} else {
		for rows.Next() {
			var h hit
			if err = rows.Scan(&h.id, &h.time); err != nil {
				log.Printf("Unable to read the path history of %s: %v", oldPath, err)
				break
			}
			hits = append(hits, h)
		}
		if err = rows.Err(); err != nil {
			log.Printf("Unable to read the path history of %s: %v", oldPath, err)
		}
		_ = rows.Close()
	}
	// newest first; among moves of the same instant the later row, so stable sort on reversed input
	for i, j := 0, len(hits)-1; i < j; i, j = i+1, j-1 {
		hits[i], hits[j] = hits[j], hits[i]
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].time > hits[j].time })
	ids := make([]string, 0, len(hits))
	seen := map[string]bool{}
	for _, h := range hits {
		if !seen[h.id] {
			seen[h.id] = true
			ids = append(ids, h.id)
		}
	}
	return ids
}

// StartupMoves returns the moves of the server that the first build applied after a restart,
// once
func (r *Registry) StartupMoves() []Move {
	r.mu.Lock()
	defer r.mu.Unlock()
	moves := r.startupMoves
	r.startupMoves = nil
	return moves
}

// markPending notes that a row has to be written
func (r *Registry) markPending(w *row) {
	r.pending[w.id] = w
}

// setLiveLocked makes w the live row at its path: a live or missing row of another id there
// becomes a tombstone. Caller holds mu.
func (r *Registry) setLiveLocked(w *row, now int64) {
	if other := r.atPath[w.path]; other != nil && other != w {
		r.tombstoneLocked(other, now)
	}
	w.state, w.missingSince, w.deletedAt = StateLive, 0, 0
	r.rows[w.id] = w
	r.atPath[w.path] = w
	r.markPending(w)
}

// tombstoneLocked makes a row deleted. Caller holds mu.
func (r *Registry) tombstoneLocked(w *row, now int64) {
	if w.id == RootID {
		return
	}
	if r.atPath[w.path] == w {
		delete(r.atPath, w.path)
	}
	delete(r.rows, w.id)
	w.state, w.deletedAt, w.missingSince = StateDeleted, now, 0
	r.markPending(w)
}

// deletedRowLocked returns the newest tombstone of a type at a path, nil if there is none.
// Caller holds mu.
func (r *Registry) deletedRowLocked(itemType string, p string) *row {
	var best *row
	for _, w := range r.pending {
		if w.state == StateDeleted && w.typ == itemType && w.path == p && (best == nil || w.deletedAt > best.deletedAt) {
			best = w
		}
	}
	w := &row{}
	err := r.db.QueryRow(`SELECT id, type, path, state, origin, account_id, created_at, missing_since, deleted_at FROM items
		WHERE state = ? AND type = ? AND path = ? ORDER BY deleted_at DESC LIMIT 1`, StateDeleted, itemType, p).
		Scan(&w.id, &w.typ, &w.path, &w.state, &w.origin, &w.accountID, &w.createdAt, &w.missingSince, &w.deletedAt)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			log.Printf("Unable to look for a deleted item at %s: %v", p, err)
		}
		return best
	}
	if pw := r.pending[w.id]; pw != nil {
		// written before, changed since
		if pw.state != StateDeleted || pw.path != p {
			return best
		}
		w = pw
	}
	if best == nil || w.deletedAt > best.deletedAt {
		best = w
	}
	return best
}

// knownRowLocked returns the row of an id, also a tombstone, nil if the id is unknown. Caller
// holds mu.
func (r *Registry) knownRowLocked(id string) *row {
	w, err := r.lookupRowLocked(id)
	if err != nil {
		log.Printf("Unable to look up the item id %s: %v", id, err)
	}
	return w
}

// lookupRowLocked returns the row of an id, also a tombstone, nil if the id is unknown, and the
// error of a database that cannot be read. Caller holds mu.
func (r *Registry) lookupRowLocked(id string) (*row, error) {
	if w := r.rows[id]; w != nil {
		return w, nil
	}
	if w := r.pending[id]; w != nil {
		return w, nil
	}
	w := &row{}
	err := r.db.QueryRow("SELECT id, type, path, state, origin, account_id, created_at, missing_since, deleted_at FROM items WHERE id = ?", id).
		Scan(&w.id, &w.typ, &w.path, &w.state, &w.origin, &w.accountID, &w.createdAt, &w.missingSince, &w.deletedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return w, nil
}

// flushLocked writes the pending rows and history in one transaction. On error they stay
// pending and are written with the next change. Caller holds mu.
func (r *Registry) flushLocked() {
	if len(r.pending) == 0 && len(r.pendingHistory) == 0 && len(r.dropHistory) == 0 && len(r.opStates) == 0 && len(r.dropOps) == 0 {
		return
	}
	if err := r.writeLocked(); err != nil {
		log.Printf("Unable to write the item registry, trying again with the next change: %v", err)
		metrics.ItemRegistryWriteErrors.Inc()
		return
	}
	r.clearPendingLocked()
}

func (r *Registry) writeLocked() error {
	if len(r.pendingHistory) > 0 {
		r.hasHistory = true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// no row may hold a live path twice between two statements: the pending rows give up
	// theirs first
	for id := range r.pending {
		if _, err = tx.ExecContext(ctx, "UPDATE items SET state = ? WHERE id = ? AND state = ?", StateMissing, id, StateLive); err != nil {
			return err
		}
	}
	ordered := make([]*row, 0, len(r.pending))
	for _, w := range r.pending {
		ordered = append(ordered, w)
	}
	// rows that are no longer live first
	sort.Slice(ordered, func(i, j int) bool {
		return ordered[i].state != StateLive && ordered[j].state == StateLive
	})
	for _, w := range ordered {
		if _, err = tx.ExecContext(ctx, `INSERT INTO items (id, type, path, state, origin, account_id, created_at, missing_since, deleted_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET type = excluded.type, path = excluded.path, state = excluded.state, origin = excluded.origin,
				account_id = excluded.account_id, created_at = excluded.created_at, missing_since = excluded.missing_since,
				deleted_at = excluded.deleted_at`,
			w.id, w.typ, w.path, w.state, w.origin, w.accountID, w.createdAt, w.missingSince, w.deletedAt); err != nil {
			return err
		}
	}
	for _, opID := range r.dropHistory {
		if _, err = tx.ExecContext(ctx, "DELETE FROM path_history WHERE op_id = ?", opID); err != nil {
			return err
		}
	}
	for _, h := range r.pendingHistory {
		if _, err = tx.ExecContext(ctx, "INSERT INTO path_history (id, type, old_path, new_path, time, account_id, cause, op_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
			h.id, h.typ, h.oldPath, h.newPath, h.time, h.accountID, h.cause, h.opID); err != nil {
			return err
		}
	}
	// the applied flags with the rows they stand for: a start never sees one without the other
	for id, op := range r.opStates {
		if _, err = tx.ExecContext(ctx, "UPDATE pending_ops SET applied = ?, made_row = ? WHERE op_id = ?", boolInt(op.applied), boolInt(op.madeRow), id); err != nil {
			return err
		}
	}
	for _, id := range r.dropOps {
		if _, err = tx.ExecContext(ctx, "DELETE FROM pending_ops WHERE op_id = ?", id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
