package reservations

import (
	"encoding/json"
	"log"
	"slices"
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

// renameKey identifies a rename record
type renameKey struct {
	page, reservation, actor string
}

func keyOf(r *collab.RenameRecord) renameKey {
	return renameKey{page: r.PageUUID, reservation: r.ReservationID, actor: r.ActorID}
}

func cloneRecord(r *collab.RenameRecord) collab.RenameRecord {
	c := *r
	c.From = slices.Clone(r.From)
	c.Earlier = slices.Clone(r.Earlier)
	c.Heads = slices.Clone(r.Heads)
	c.Ranges = slices.Clone(r.Ranges)
	return c
}

// loadRenames reads the rename records into memory
func (m *Manager) loadRenames() error {
	rows, err := m.db.Query(`SELECT page_uuid, reservation_id, actor_id, page_path, from_paths, earlier_paths, final_path, heads, ranges
		FROM rename_records`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		r := &collab.RenameRecord{}
		var from, earlier, heads, ranges string
		if err = rows.Scan(&r.PageUUID, &r.ReservationID, &r.ActorID, &r.PagePath, &from, &earlier, &r.Final, &heads, &ranges); err != nil {
			return err
		}
		for _, f := range []struct {
			s string
			v any
		}{{from, &r.From}, {earlier, &r.Earlier}, {heads, &r.Heads}, {ranges, &r.Ranges}} {
			if err := json.Unmarshal([]byte(f.s), f.v); err != nil {
				log.Printf("Rename record %s/%s cannot be read: %v", r.PageUUID, r.ReservationID, err)
			}
		}
		m.renames[keyOf(r)] = r
	}
	return rows.Err()
}

// saveRenameLocked writes a rename record into the table and memory. Caller holds mu.
func (m *Manager) saveRenameLocked(r *collab.RenameRecord) error {
	encode := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil || string(b) == "null" {
			return "[]"
		}
		return string(b)
	}
	if _, err := m.db.Exec(`INSERT OR REPLACE INTO rename_records (page_uuid, reservation_id, actor_id, page_path, from_paths,
		earlier_paths, final_path, heads, ranges) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.PageUUID, r.ReservationID, r.ActorID, r.PagePath, encode(r.From), encode(r.Earlier), r.Final, encode(r.Heads),
		encode(r.Ranges)); err != nil {
		return err
	}
	m.renames[keyOf(r)] = r
	return nil
}

// deleteRenameLocked removes a rename record. Caller holds mu.
func (m *Manager) deleteRenameLocked(k renameKey) error {
	if _, err := m.db.Exec(`DELETE FROM rename_records WHERE page_uuid = ? AND reservation_id = ? AND actor_id = ?`, k.page, k.reservation, k.actor); err != nil {
		return err
	}
	delete(m.renames, k)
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

// recordRenamesLocked creates or updates the rename records of a reservation whose path is not
// the one the client asked for: one per page and actor it names. previous is the path before a
// rename at completion, "" at registration. It returns the pages to schedule. Caller holds mu.
func (m *Manager) recordRenamesLocked(r *Reservation, previous string) []string {
	var pages []string
	for _, d := range r.Documents {
		if d.PageUUID == "" {
			continue
		}
		// the client wrote its links from the path it knew the page by
		pagePath := d.Path
		if _, rej := validatePath(pagePath); rej != nil {
			pagePath = d.CurrentPath
		}
		rec := &collab.RenameRecord{PageUUID: d.PageUUID, ReservationID: r.ReservationID, ActorID: d.ActorID, PagePath: pagePath}
		old := m.renames[keyOf(rec)]
		if old != nil {
			c := cloneRecord(old)
			rec = &c
		}
		changed := old == nil
		if !slices.Contains(rec.From, r.RequestedPath) {
			rec.From = append(rec.From, r.RequestedPath)
			changed = true
		}
		for _, p := range []string{previous, rec.Final} {
			// links the worker or the client's re-keyed staging wrote may point there
			if p != "" && p != r.Path && !slices.Contains(rec.From, p) && !slices.Contains(rec.Earlier, p) {
				rec.Earlier = append(rec.Earlier, p)
				changed = true
			}
		}
		if rec.Final != r.Path {
			rec.Final = r.Path
			changed = true
		}
		if !changed {
			continue
		}
		// look at every link again: the ones rewritten before point to the old final path
		rec.Heads, rec.Ranges = nil, nil
		if err := m.saveRenameLocked(rec); err != nil {
			log.Printf("Unable to store the rename record of %s for page %s: %v", r.ReservationID, d.PageUUID, err)
			continue
		}
		if !slices.Contains(pages, d.PageUUID) {
			pages = append(pages, d.PageUUID)
		}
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
	for k, r := range m.renames {
		if k.page == pageUUID && m.activeLocked(k.reservation) {
			out = append(out, cloneRecord(r))
		}
	}
	slices.SortFunc(out, func(a, b collab.RenameRecord) int {
		if a.ReservationID != b.ReservationID {
			if a.ReservationID < b.ReservationID {
				return -1
			}
			return 1
		}
		if a.ActorID < b.ActorID {
			return -1
		}
		return 1
	})
	return out
}

// StoreRename stores the heads and ranges of a run of the rename worker. A record that changed
// meanwhile (a rename at completion) keeps its new paths and is looked at again.
func (m *Manager) StoreRename(r collab.RenameRecord) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur := m.renames[keyOf(&r)]
	if cur == nil || cur.Final != r.Final || !slices.Equal(cur.From, r.From) || !slices.Equal(cur.Earlier, r.Earlier) {
		return
	}
	c := cloneRecord(cur)
	c.Heads, c.Ranges = slices.Clone(r.Heads), slices.Clone(r.Ranges)
	if err := m.saveRenameLocked(&c); err != nil {
		log.Printf("Unable to store the run of the rename record %s/%s: %v", r.PageUUID, r.ReservationID, err)
	}
}

// RenamedFrom reports whether a path is one a client asked for in the page while an active rename
// record takes its links to another path: the late fix treats it as existing there
func (m *Manager) RenamedFrom(pageUUID string, relPath string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, r := range m.renames {
		if k.page == pageUUID && slices.Contains(r.From, relPath) && m.activeLocked(k.reservation) {
			return true
		}
	}
	return false
}

// HasRenameActor reports whether the page has an active rename record of one of the actors
func (m *Manager) HasRenameActor(pageUUID string, actors []string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k := range m.renames {
		if k.page == pageUUID && slices.Contains(actors, k.actor) && m.activeLocked(k.reservation) {
			return true
		}
	}
	return false
}

// moveRenamesLocked maps the paths of the rename records with the move of a folder. The mapped
// paths are added, the old ones kept: the move engine does not rewrite links to paths that do
// not exist, so the client's links may point to either. It returns the pages whose records
// changed. Caller holds mu.
func (m *Manager) moveRenamesLocked(oldRel string, newRel string) []string {
	var pages []string
	for _, r := range m.renames {
		c := cloneRecord(r)
		changed := false
		for _, list := range []*[]string{&c.From, &c.Earlier} {
			for _, p := range *list {
				if mapped, ok := wiki.MovePath(p, oldRel, newRel); ok && !slices.Contains(*list, mapped) {
					*list = append(*list, mapped)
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
	return pages
}

// cleanupRenamesLocked removes the rename records that will never be active again. Caller holds
// mu.
func (m *Manager) cleanupRenamesLocked() {
	for k := range m.renames {
		r := m.items[k.reservation]
		if r != nil && (r.pending() || r.State == StateDone && m.now().Sub(r.UpdatedAt) < RenameRetention) {
			continue
		}
		if err := m.deleteRenameLocked(k); err != nil {
			log.Printf("Unable to remove the rename record %s/%s: %v", k.page, k.reservation, err)
		}
	}
}
