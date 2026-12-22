package reservations

import (
	"database/sql"
	"encoding/json"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/collab"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
)

// Rename records: when the server puts a file at another path than the client asked for, it
// rewrites the client's links to it, scoped to the pages the client named and the actor that
// wrote the links, see docs/offline-resources.md section 8. The rewrite itself is the rename
// worker in collab.

// RenameRetention is how long rename records stay active after their file is done
const RenameRetention = 30 * 24 * time.Hour

// MaxRenameRecords is the largest number of rename records of one reservation: two registrations
// with MaxDocuments pages, or a few pages after many rebases. Every record is a row.
const MaxRenameRecords = 2 * MaxDocuments

// renameKey identifies a rename record
type renameKey struct {
	page, reservation, actor string
}

func keyOf(r *collab.RenameRecord) renameKey {
	return renameKey{page: r.PageUUID, reservation: r.ReservationID, actor: r.ActorID}
}

func cloneRecord(r *collab.RenameRecord) collab.RenameRecord {
	return r.Clone()
}

// loadRenames reads the rename records into memory
func (m *Manager) loadRenames() error {
	rows, err := m.db.Query(`SELECT page_uuid, reservation_id, actor_id, page_path, page_moved, page_path_heads, from_paths,
		earlier_paths, final_path, heads, ranges, markers, pending FROM rename_records`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		r := &collab.RenameRecord{}
		var moved int
		var pagePathHeads, from, earlier, heads, ranges, markers, pending string
		if err = rows.Scan(&r.PageUUID, &r.ReservationID, &r.ActorID, &r.PagePath, &moved, &pagePathHeads, &from, &earlier,
			&r.Final, &heads, &ranges, &markers, &pending); err != nil {
			return err
		}
		r.PageMoved = moved != 0
		for _, f := range []struct {
			s string
			v any
		}{{pagePathHeads, &r.PagePathHeads}, {from, &r.From}, {earlier, &r.Earlier}, {heads, &r.Heads}, {ranges, &r.Ranges},
			{markers, &r.Markers}, {pending, &r.Pending}} {
			if err := json.Unmarshal([]byte(f.s), f.v); err != nil {
				log.Printf("Rename record %s/%s cannot be read: %v", r.PageUUID, r.ReservationID, err)
			}
		}
		m.putRenameLocked(r)
	}
	return rows.Err()
}

// putRenameLocked puts a record into memory. Caller holds mu.
func (m *Manager) putRenameLocked(r *collab.RenameRecord) {
	page := m.renames[r.PageUUID]
	if page == nil {
		page = map[renameKey]*collab.RenameRecord{}
		m.renames[r.PageUUID] = page
	}
	page[keyOf(r)] = r
}

// renameLocked returns a record, nil if there is none. Caller holds mu.
func (m *Manager) renameLocked(k renameKey) *collab.RenameRecord {
	return m.renames[k.page][k]
}

// saveRenameLocked writes a rename record into the table and memory. Caller holds mu.
func (m *Manager) saveRenameLocked(r *collab.RenameRecord) error {
	if err := insertRename(m.db, r); err != nil {
		return err
	}
	m.putRenameLocked(r)
	return nil
}

// saveRenamesLocked writes rename records in one transaction, all or none. Caller holds mu.
func (m *Manager) saveRenamesLocked(records []*collab.RenameRecord) error {
	if len(records) == 0 {
		return nil
	}
	tx, err := m.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, r := range records {
		if err = insertRename(tx, r); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	for _, r := range records {
		m.putRenameLocked(r)
	}
	return nil
}

// insertRename writes the row of a rename record, with the database or a transaction
func insertRename(db interface {
	Exec(query string, args ...any) (sql.Result, error)
}, r *collab.RenameRecord) error {
	encode := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil || string(b) == "null" {
			return "[]"
		}
		return string(b)
	}
	moved := 0
	if r.PageMoved {
		moved = 1
	}
	pending, err := json.Marshal(r.Pending)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT OR REPLACE INTO rename_records (page_uuid, reservation_id, actor_id, page_path, page_moved,
		page_path_heads, from_paths, earlier_paths, final_path, heads, ranges, markers, pending)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.PageUUID, r.ReservationID, r.ActorID, r.PagePath, moved, encode(r.PagePathHeads), encode(r.From), encode(r.Earlier),
		r.Final, encode(r.Heads), encode(r.Ranges), encode(r.Markers), string(pending))
	return err
}

// deleteRenameLocked removes a rename record. Caller holds mu.
func (m *Manager) deleteRenameLocked(k renameKey) error {
	if _, err := m.db.Exec(`DELETE FROM rename_records WHERE page_uuid = ? AND reservation_id = ? AND actor_id = ?`, k.page, k.reservation, k.actor); err != nil {
		return err
	}
	delete(m.renames[k.page], k)
	if len(m.renames[k.page]) == 0 {
		delete(m.renames, k.page)
	}
	return nil
}

// activeLocked reports whether the rename records of a reservation are active: while its file is
// pending, and until RenameRetention after it is done. Caller holds mu.
func (m *Manager) activeLocked(reservationID string) bool {
	r := m.items[reservationID]
	if r == nil {
		return false
	}
	return r.pending() || r.State == StateDone && m.now().Sub(r.UpdatedAt) < RenameRetention
}

// recordRenamesLocked creates or updates the rename records of a reservation: one per page and
// actor it names, when the final path is not the requested one or the reservation has records
// already (from an earlier try of the same reservationId, or of another actor). previous is the
// path before a rename at completion, "" at registration. It returns the pages to schedule.
// Caller holds mu.
func (m *Manager) recordRenamesLocked(r *Reservation, previous string) []string {
	// the records of earlier tries, also of pages and actors this one does not name: their
	// final path changes too
	type target struct {
		key renameKey
		doc *DocumentLink
	}
	var targets []target
	seen := map[renameKey]bool{}
	for i := range r.Documents {
		d := &r.Documents[i]
		k := renameKey{page: d.PageUUID, reservation: r.ReservationID, actor: d.ActorID}
		if d.PageUUID != "" && !seen[k] {
			seen[k] = true
			targets = append(targets, target{key: k, doc: d})
		}
	}
	// the paths the records of the reservation cover, for the record of a new page or actor: moves
	// added to them, and the client may have the links the worker wrote
	var from, earlier []string
	count := 0
	add := func(list *[]string, paths ...string) {
		for _, p := range paths {
			if !slices.Contains(*list, p) {
				*list = append(*list, p)
			}
		}
	}
	for _, records := range m.renames {
		for k, rec := range records {
			if k.reservation != r.ReservationID {
				continue
			}
			count++
			add(&from, rec.From...)
			add(&earlier, rec.Earlier...)
			if rec.Final != r.Path {
				add(&earlier, rec.Final)
			}
			if !seen[k] {
				seen[k] = true
				targets = append(targets, target{key: k})
			}
		}
	}
	var pages []string
	var changes []*collab.RenameRecord
	skipped := 0
	for _, t := range targets {
		old := m.renameLocked(t.key)
		if old == nil && !r.Renamed && len(from) == 0 && len(earlier) == 0 {
			continue
		}
		var rec *collab.RenameRecord
		if old != nil {
			c := cloneRecord(old)
			rec = &c
		} else {
			if count >= MaxRenameRecords {
				skipped++
				continue
			}
			count++
			d := t.doc
			// the client wrote its links from the path it knew the page by
			pagePath := d.Path
			if _, rej := validatePath(pagePath); rej != nil {
				pagePath = d.CurrentPath
			}
			rec = &collab.RenameRecord{PageUUID: d.PageUUID, ReservationID: r.ReservationID, ActorID: d.ActorID, PagePath: pagePath,
				From: slices.Clone(from), Earlier: slices.Clone(earlier)}
		}
		changed := old == nil
		if r.RequestedPath != r.Path && !slices.Contains(rec.From, r.RequestedPath) {
			rec.From = append(rec.From, r.RequestedPath)
			changed = true
		}
		for _, p := range []string{previous, rec.Final} {
			// links the worker wrote may point there
			if p != "" && p != r.Path && !slices.Contains(rec.From, p) && !slices.Contains(rec.Earlier, p) {
				rec.Earlier = append(rec.Earlier, p)
				changed = true
			}
		}
		if rec.Final != r.Path {
			rec.Final = r.Path
			changed = true
		}
		// a new try got the requested path itself: links to it are right, and the late fix may
		// treat it like any other path
		if i := slices.Index(rec.From, r.Path); i >= 0 {
			rec.From = slices.Delete(rec.From, i, i+1)
			rec.ForgetPath(r.Path)
			changed = true
		}
		if !changed {
			continue
		}
		// look at every link again: the ones rewritten before point to the old final path. Paths
		// with a marker keep it.
		rec.Heads, rec.Ranges = nil, nil
		changes = append(changes, rec)
		if !slices.Contains(pages, rec.PageUUID) {
			pages = append(pages, rec.PageUUID)
		}
	}
	if skipped > 0 {
		log.Printf("Reservation %s has %d rename records, the most it may have: %d more were left out", r.ReservationID, count, skipped)
	}
	if err := m.saveRenamesLocked(changes); err != nil {
		log.Printf("Unable to store the rename records of %s: %v", r.ReservationID, err)
		return nil
	}
	return pages
}

// schedule asks the rename worker to look at the pages
func (m *Manager) schedule(pages []string) {
	for _, p := range pages {
		m.sync.ScheduleRenames(p)
	}
}

// RenameRecords returns the active rename records of a page
func (m *Manager) RenameRecords(pageUUID string) []collab.RenameRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []collab.RenameRecord
	for k, r := range m.renames[pageUUID] {
		if m.activeLocked(k.reservation) {
			out = append(out, cloneRecord(r))
		}
	}
	slices.SortFunc(out, func(a, b collab.RenameRecord) int {
		if c := strings.Compare(a.ReservationID, b.ReservationID); c != 0 {
			return c
		}
		return strings.Compare(a.ActorID, b.ActorID)
	})
	return out
}

// RenamePages returns the pages with active rename records that are not finished, for the worker at
// startup
func (m *Manager) RenamePages() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for page, records := range m.renames {
		for k, r := range records {
			if m.activeLocked(k.reservation) && !r.Finished() {
				out = append(out, page)
				break
			}
		}
	}
	slices.Sort(out)
	return out
}

// StoreRenames stores what a run of the rename worker found out about records of a page, all or
// none. A record whose paths changed since it was read (a rename at completion, a folder move)
// keeps its new paths and is looked at again: then it returns collab.ErrRenameChanged.
func (m *Manager) StoreRenames(records []collab.RenameRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	changes := make([]*collab.RenameRecord, 0, len(records))
	for i := range records {
		r := &records[i]
		cur := m.renameLocked(keyOf(r))
		if cur == nil || cur.Final != r.Final || !slices.Equal(cur.From, r.From) || !slices.Equal(cur.Earlier, r.Earlier) {
			return collab.ErrRenameChanged
		}
		// a move of the page may have come in between, which the run does not know
		next, now := r.Clone(), cur.Clone()
		next.PagePath, next.PageMoved, next.PagePathHeads = now.PagePath, now.PageMoved, now.PagePathHeads
		changes = append(changes, &next)
	}
	return m.saveRenamesLocked(changes)
}

// RenamedFrom reports whether a path is one a client asked for in the page while an active rename
// record takes its links to another path: the late fix treats it as existing there
func (m *Manager) RenamedFrom(pageUUID string, relPath string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, r := range m.renames[pageUUID] {
		if slices.Contains(r.From, relPath) && m.activeLocked(k.reservation) {
			return true
		}
	}
	return false
}

// HasRenameActor reports whether the page has an active rename record of one of the actors that the
// worker still has to look at
func (m *Manager) HasRenameActor(pageUUID string, actors []string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, r := range m.renames[pageUUID] {
		if slices.Contains(actors, k.actor) && m.activeLocked(k.reservation) && !r.Finished() {
			return true
		}
	}
	return false
}

// HasRenameRecords reports whether a page has rename records, active or not
func (m *Manager) HasRenameRecords(pageUUID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.renames[pageUUID]) > 0
}

// PageMoved notes that a page with rename records moved, with the heads of the page at the
// move: from now on, a link is read from the path the client knew the page by only if it was in
// the page at these heads. The first move counts. Caller holds the lock of the sync server and
// fsLock.
func (m *Manager) PageMoved(pageUUID string, heads []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.renames[pageUUID] {
		if r.PageMoved {
			continue
		}
		c := cloneRecord(r)
		c.PageMoved, c.PagePathHeads = true, slices.Clone(heads)
		if err := m.saveRenameLocked(&c); err != nil {
			log.Printf("Unable to note the move of page %s in rename record %s: %v", pageUUID, r.ReservationID, err)
		}
	}
}

// CopyRenameActor copies the rename records of an actor in a page to another actor: the
// transfer of an archived epoch writes the changes of an actor with a fresh actor of the same
// subject when the actor already wrote after the transfer marker, and the links of those
// changes still need the records
func (m *Manager) CopyRenameActor(pageUUID string, from string, to string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var copies []collab.RenameRecord
	for k, r := range m.renames[pageUUID] {
		if k.actor == from {
			c := cloneRecord(r)
			c.ForActor(to)
			copies = append(copies, c)
		}
	}
	for i := range copies {
		if err := m.saveRenameLocked(&copies[i]); err != nil {
			log.Printf("Unable to copy the rename record %s/%s to actor %s: %v", pageUUID, copies[i].ReservationID, to, err)
		}
	}
	if len(copies) > 0 {
		m.schedule([]string{pageUUID})
	}
}

// moveRenamesLocked maps the paths of the rename records with the move of a folder. The mapped
// paths are added, the old ones kept: the move engine does not rewrite links to paths that do
// not exist, so the client's links may point to either. It returns the pages whose records
// changed. Caller holds mu.
func (m *Manager) moveRenamesLocked(oldRel string, newRel string) []string {
	var pages []string
	for _, records := range m.renames {
		for _, r := range records {
			c := cloneRecord(r)
			changed := false
			for _, list := range []*[]string{&c.From, &c.Earlier} {
				for _, p := range *list {
					if mapped, ok := wiki.MovePath(p, oldRel, newRel); ok && !slices.Contains(*list, mapped) {
						*list = append(*list, mapped)
						c.FollowPath(p, mapped)
						changed = true
					}
				}
			}
			if mapped, ok := wiki.MovePath(r.Final, oldRel, newRel); ok && mapped != r.Final {
				if !slices.Contains(c.Earlier, r.Final) {
					c.Earlier = append(c.Earlier, r.Final)
				}
				c.Final = mapped
				changed = true
			}
			if !changed {
				continue
			}
			// the links rewritten before point to the old final path, which the move engine
			// rewrote; new links may point to the mapped paths
			c.Heads, c.Ranges = nil, nil
			if err := m.saveRenameLocked(&c); err != nil {
				log.Printf("Unable to move the rename record %s/%s: %v", r.PageUUID, r.ReservationID, err)
				continue
			}
			if !slices.Contains(pages, r.PageUUID) {
				pages = append(pages, r.PageUUID)
			}
		}
	}
	return pages
}

// cleanupRenamesLocked removes the rename records that will never be active again: their
// reservation is gone, or done for longer than RenameRetention. The records of a rejected,
// cancelled or expired registration stay with it: a new try of the same reservationId continues
// them, so links the worker wrote to an earlier final path are found again. Caller holds mu.
func (m *Manager) cleanupRenamesLocked() {
	var gone []renameKey
	for _, records := range m.renames {
		for k := range records {
			r := m.items[k.reservation]
			if r == nil || r.State == StateDone && m.now().Sub(r.UpdatedAt) >= RenameRetention {
				gone = append(gone, k)
			}
		}
	}
	for _, k := range gone {
		if err := m.deleteRenameLocked(k); err != nil {
			log.Printf("Unable to remove the rename record %s/%s: %v", k.page, k.reservation, err)
		}
	}
}
