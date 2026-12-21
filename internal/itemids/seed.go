package itemids

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"time"
)

const (
	// redirectsFile is the redirect table of the backend before the registry
	redirectsFile = "redirects.json"
	// RedirectsMigrated is redirects.json after the migration, kept for a rebuild
	RedirectsMigrated = "redirects.json.migrated"
)

// StateHint is an Automerge state of a document: its uuid, its path, the item id in its sidecar
// ("" if it has none) and the time of its last change
type StateHint struct {
	UUID   string
	Path   string
	ItemID string
	Time   time.Time
}

// ReservationHint is a done reservation whose final path holds the item it created
type ReservationHint struct {
	Path   string
	ItemID string
}

// Hints is what the seed reads from the rest of the state directory
type Hints struct {
	// DocsRoot is the docs folder, for the legacy ids
	DocsRoot string
	// ActiveStates and DeletedStates are the Automerge states of documents
	ActiveStates  []StateHint
	DeletedStates []StateHint
	// Reservations are the done reservations, used by a rebuild
	Reservations []ReservationHint
	// Rebuild takes the ids of the states and the reservations before the legacy ids
	Rebuild bool
}

// redirectEntry is an entry of redirects.json
type redirectEntry struct {
	Time      time.Time `json:"time"`
	Type      string    `json:"type"`
	OldPath   string    `json:"oldPath"`
	NewPath   string    `json:"newPath"`
	UUID      string    `json:"uuid,omitempty"`
	AccountID string    `json:"accountId,omitempty"`
}

// Seed fills a new registry, see docs/stable-ids.md sections 6 and 8: every item of entries
// gets its id (the legacy id, or for a rebuild the id of its state or reservation first), the
// Automerge states get item ids, deleted states at free paths tombstones, and redirects.json
// becomes the path history. It returns the item id of every state (by uuid) whose sidecar must
// change; the caller writes them and then calls MarkSeeded.
func (r *Registry) Seed(entries []Entry, hints Hints) (map[string]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	used := map[string]bool{}
	live := map[string]*row{}
	var rows []*row

	activeAt := map[string]StateHint{}
	for _, s := range hints.ActiveStates {
		activeAt[s.Path] = s
	}
	reservationAt := map[string]string{}
	for _, res := range hints.Reservations {
		reservationAt[res.Path] = res.ItemID
	}

	for _, e := range entries {
		id := ""
		if e.Path == "" {
			id = RootID
		}
		if id == "" && hints.Rebuild {
			if s, ok := activeAt[e.Path]; ok && e.Type == TypeDocument && s.ItemID != "" && !used[s.ItemID] {
				id = s.ItemID
			} else if rid := reservationAt[e.Path]; rid != "" && !used[rid] {
				id = rid
			}
		}
		if id == "" {
			id = LegacyID(hints.DocsRoot, e.Path)
			if used[id] {
				fresh := NewID()
				log.Printf("The id %s of %s is taken by another item, it gets the new id %s", id, e.Path, fresh)
				id = fresh
			}
		}
		used[id] = true
		w := &row{id: id, typ: e.Type, path: e.Path, state: StateLive, origin: OriginLegacy}
		rows = append(rows, w)
		live[e.Path] = w
	}

	// the item ids of the states
	assign := map[string]string{}
	set := func(s StateHint, id string) {
		if s.ItemID != id {
			assign[s.UUID] = id
		}
	}
	for _, s := range hints.ActiveStates {
		if w := live[s.Path]; w != nil && w.typ == TypeDocument {
			set(s, w.id)
		} else if s.ItemID != "" {
			// no document at its path: it never comes back for another item
			assign[s.UUID] = ""
		}
	}
	deletedAt := map[string][]StateHint{}
	for _, s := range hints.DeletedStates {
		deletedAt[s.Path] = append(deletedAt[s.Path], s)
	}
	paths := make([]string, 0, len(deletedAt))
	for p := range deletedAt {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		states := deletedAt[p]
		// newest first
		sort.SliceStable(states, func(i, j int) bool { return states[i].Time.After(states[j].Time) })
		if w := live[p]; w != nil && w.typ == TypeDocument {
			if _, hasActive := activeAt[p]; hasActive {
				// the deleted states belong to earlier items
				for _, s := range states {
					if s.ItemID != "" && s.ItemID != w.id && !used[s.ItemID] {
						used[s.ItemID] = true
						rows = append(rows, tombstone(s.ItemID, s))
					} else {
						set(s, "")
					}
				}
				continue
			}
			for _, s := range states {
				set(s, w.id)
			}
			continue
		}
		for i, s := range states {
			id := s.ItemID
			if id == "" || used[id] {
				id = LegacyID(hints.DocsRoot, p)
				if i > 0 || used[id] {
					id = NewID()
				}
			}
			used[id] = true
			rows = append(rows, tombstone(id, s))
			set(s, id)
		}
	}

	history, err := r.migratedHistory(hints, live)
	if err != nil {
		return nil, err
	}

	if err = r.writeSeed(rows, history); err != nil {
		return nil, err
	}
	r.hasHistory = len(history) > 0
	r.rows, r.atPath = map[string]*row{}, map[string]*row{}
	for _, w := range rows {
		if w.state == StateLive {
			r.rows[w.id] = w
			r.atPath[w.path] = w
		}
	}
	if !hints.Rebuild {
		if err = os.Rename(filepath.Join(r.dir, redirectsFile), filepath.Join(r.dir, RedirectsMigrated)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	log.Printf("Seeded the item registry: %d items, %d deleted documents, %d moves; %d document states get new item ids",
		len(live), len(rows)-len(live), len(history), len(assign))
	return assign, nil
}

// MarkSeeded writes the marker after the seed and the sidecars were written
func (r *Registry) MarkSeeded() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	f, err := os.OpenFile(filepath.Join(r.dir, MigratedMarker), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString("The item registry items.db was seeded on " + r.now().UTC().Format(time.RFC3339) + ". Without items.db the server refuses to start.\n")
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		r.needsSeed = false
	}
	return err
}

func tombstone(id string, s StateHint) *row {
	return &row{id: id, typ: TypeDocument, path: s.Path, state: StateDeleted, origin: OriginLegacy, deletedAt: s.Time.UnixMilli()}
}

// migratedHistory turns redirects.json (or the copy the migration kept) into path history rows,
// with the item each entry leads to now; entries of items that no longer exist are dropped
func (r *Registry) migratedHistory(hints Hints, live map[string]*row) ([]historyRow, error) {
	data, err := os.ReadFile(filepath.Join(r.dir, redirectsFile))
	if errors.Is(err, os.ErrNotExist) {
		data, err = os.ReadFile(filepath.Join(r.dir, RedirectsMigrated))
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var entries []redirectEntry
	if err = json.Unmarshal(data, &entries); err != nil {
		// a table the old backend could not read either: it moved it aside and started anew
		log.Printf("The redirect table cannot be read, no path history is migrated: %v", err)
		return nil, nil
	}
	stateAt := map[string]string{}
	for _, s := range hints.ActiveStates {
		stateAt[s.UUID] = s.Path
	}
	var out []historyRow
	for i, e := range entries {
		current := ""
		if e.UUID != "" {
			current = stateAt[e.UUID]
		} else {
			current = e.NewPath
			for _, later := range entries[i+1:] {
				if later.Type == e.Type && later.OldPath == current {
					current = later.NewPath
				}
			}
		}
		w := live[current]
		if current == "" || w == nil || w.typ != e.Type {
			continue
		}
		out = append(out, historyRow{id: w.id, typ: e.Type, oldPath: e.OldPath, newPath: e.NewPath, time: e.Time.UnixMilli(),
			accountID: e.AccountID, cause: CauseMigrated})
	}
	return out, nil
}

func (r *Registry) writeSeed(rows []*row, history []historyRow) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range []string{"DELETE FROM items", "DELETE FROM path_history", "DELETE FROM pending_ops"} {
		if _, err = tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	for _, w := range rows {
		if _, err = tx.ExecContext(ctx, `INSERT INTO items (id, type, path, state, origin, account_id, created_at, missing_since, deleted_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, w.id, w.typ, w.path, w.state, w.origin, w.accountID, w.createdAt, w.missingSince, w.deletedAt); err != nil {
			return fmt.Errorf("item %s at %s: %w", w.id, w.path, err)
		}
	}
	for _, h := range history {
		if _, err = tx.ExecContext(ctx, "INSERT INTO path_history (id, type, old_path, new_path, time, account_id, cause) VALUES (?, ?, ?, ?, ?, ?, ?)",
			h.id, h.typ, h.oldPath, h.newPath, h.time, h.accountID, h.cause); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	r.ops = map[int64]*Op{}
	r.pending = map[string]*row{}
	r.pendingHistory = nil
	return nil
}
