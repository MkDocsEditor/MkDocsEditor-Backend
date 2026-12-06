package activity

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"path"
	"slices"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
)

// FeedAudience is who sees the feed entries of a section and everything below it. The nearest
// setting wins, so a subsection can open up again with Everyone. It hides feed entries only:
// the pages stay readable for everyone (docs/dashboard.md).
type FeedAudience struct {
	Path string
	// Everyone overrides the setting of a section above
	Everyone bool
	// AccountIDs see the entries when Everyone is false
	AccountIDs []string
	// DeletedAt is set for the setting of a deleted section: it applies to the entries up to
	// then, for the feed retention
	DeletedAt time.Time
}

// FeedAudiences returns the settings of the sections that exist, by path
func (s *Store) FeedAudiences() ([]FeedAudience, error) {
	all, err := s.allFeedAudiences()
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(a FeedAudience) bool { return !a.DeletedAt.IsZero() }), nil
}

// allFeedAudiences returns the settings with those of deleted sections, by path
func (s *Store) allFeedAudiences() ([]FeedAudience, error) {
	rows, err := s.db.Query(`SELECT path, everyone, account_ids, deleted_at FROM feed_audiences ORDER BY path, deleted_at`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []FeedAudience{}
	for rows.Next() {
		var (
			a         FeedAudience
			ids       string
			deletedAt int64
		)
		if err = rows.Scan(&a.Path, &a.Everyone, &ids, &deletedAt); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(ids), &a.AccountIDs); err != nil {
			return nil, err
		}
		if deletedAt > 0 {
			a.DeletedAt = time.UnixMilli(deletedAt).UTC()
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// SetFeedAudience sets who sees the feed entries of the section at path: everyone, or the
// accounts. It returns false if the setting was the same.
func (s *Store) SetFeedAudience(sectionPath string, everyone bool, accountIDs []string) (bool, error) {
	ids := []string{}
	if !everyone {
		ids = slices.Compact(slices.Sorted(slices.Values(accountIDs)))
	}
	res, err := s.db.Exec(`INSERT INTO feed_audiences (path, everyone, account_ids) VALUES (?, ?, ?)
		ON CONFLICT (path) WHERE deleted_at = 0 DO UPDATE SET everyone = excluded.everyone, account_ids = excluded.account_ids
		WHERE everyone != excluded.everyone OR account_ids != excluded.account_ids`, sectionPath, everyone, mustJSON(ids))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// RemoveFeedAudience removes the setting of the section at path, which then inherits again. It
// returns false if it had none.
func (s *Store) RemoveFeedAudience(sectionPath string) (bool, error) {
	res, err := s.db.Exec(`DELETE FROM feed_audiences WHERE path = ? AND deleted_at = 0`, sectionPath)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// RecordSectionMove records the move of a section in the feed and moves the feed audiences of
// the section and the sections below it, in one transaction, so the feed never sees one without
// the other. It returns whether a setting moved. Unlike RecordItem it waits for the database,
// but it is written after the entries queued before, so the ids of the feed follow the order
// of the calls: an entry of a page in the section, recorded just before the move, follows it.
func (s *Store) RecordSectionMove(oldPath string, newPath string, author string) (bool, error) {
	moved := false
	at := s.now()
	var id int64
	var recordErr error
	err := s.inOrder(func() {
		id, recordErr = s.recordItem(KindMoved, wiki.TypeSection, newPath, oldPath, author, at, func(tx *sql.Tx, _ int64) error {
			var err error
			moved, err = moveFeedAudiences(tx, oldPath, newPath)
			return err
		})
	})
	if err == nil {
		err = recordErr
	}
	if err != nil {
		return false, err
	}
	s.feedChanged(id)
	return moved, nil
}

// moveFeedAudiences changes the paths of the settings of a moved section and the sections below
// it. Those of deleted sections stay: they belong to the path at their deletion.
func moveFeedAudiences(tx *sql.Tx, oldPath string, newPath string) (bool, error) {
	rows, err := tx.Query(`SELECT id, path FROM feed_audiences WHERE deleted_at = 0 AND (path = ? OR (path >= ? AND path < ?))`,
		oldPath, oldPath+"/", oldPath+"0")
	if err != nil {
		return false, err
	}
	type row struct {
		id   int64
		path string
	}
	var moved []row
	for rows.Next() {
		var r row
		if err = rows.Scan(&r.id, &r.path); err != nil {
			_ = rows.Close()
			return false, err
		}
		if p, ok := wiki.MovePath(r.path, oldPath, newPath); ok {
			r.path = p
			moved = append(moved, r)
		}
	}
	_ = rows.Close()
	if err = rows.Err(); err != nil {
		return false, err
	}
	for _, r := range moved {
		// a live setting left at the new path (outside the app) loses against the moved one
		if _, err = tx.Exec(`DELETE FROM feed_audiences WHERE path = ? AND deleted_at = 0 AND id != ?`, r.path, r.id); err != nil {
			return false, err
		}
		if _, err = tx.Exec(`UPDATE feed_audiences SET path = ? WHERE id = ?`, r.path, r.id); err != nil {
			return false, err
		}
	}
	return len(moved) > 0, nil
}

// RecordSectionDelete records the deletion of a section in the feed and keeps the feed
// audiences of the section and the sections below it for the entries up to then, with the time
// of the deleted entry. A new section at the same path starts without a setting. It returns
// whether a setting was there. Like RecordSectionMove it waits for the database, after the
// entries queued before.
func (s *Store) RecordSectionDelete(sectionPath string, author string) (bool, error) {
	had := false
	at := s.now()
	var id int64
	var recordErr error
	err := s.inOrder(func() {
		id, recordErr = s.recordItem(KindDeleted, wiki.TypeSection, sectionPath, "", author, at, func(tx *sql.Tx, _ int64) error {
			res, err := tx.Exec(`UPDATE feed_audiences SET deleted_at = ? WHERE deleted_at = 0 AND (path = ? OR (path >= ? AND path < ?))`,
				at.UnixMilli(), sectionPath, sectionPath+"/", sectionPath+"0")
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			had = n > 0
			return err
		})
	})
	if err == nil {
		err = recordErr
	}
	if err != nil {
		return false, err
	}
	s.feedChanged(id)
	return had, nil
}

// feedEvent is a move or the deletion of a section in the feed: what changes the meaning of
// the paths of older entries
type feedEvent struct {
	time, id         int64
	deleted          bool
	oldPath, newPath string
}

// feedVisibility decides whether an account sees a feed entry
type feedVisibility struct {
	viewer string
	// live settings by path; those of deleted sections by path and deletion time
	live    map[string]FeedAudience
	deleted map[deletedKey]FeedAudience
	// moves and section deletions, oldest first
	events []feedEvent
	// counts reports whether an account in an audience counts; nil: all do
	counts func(accountID string) bool
}

type deletedKey struct {
	path string
	at   int64
}

// newFeedVisibility loads the settings, the moves and the section deletions of the feed
func (s *Store) newFeedVisibility(viewer string, counts func(string) bool) (*feedVisibility, error) {
	v := &feedVisibility{viewer: viewer, live: map[string]FeedAudience{}, deleted: map[deletedKey]FeedAudience{}, counts: counts}
	all, err := s.allFeedAudiences()
	if err != nil {
		return nil, err
	}
	if len(all) == 0 {
		return v, nil
	}
	for _, a := range all {
		if a.DeletedAt.IsZero() {
			v.live[a.Path] = a
		} else {
			v.deleted[deletedKey{a.Path, a.DeletedAt.UnixMilli()}] = a
		}
	}
	rows, err := s.db.Query(`SELECT time, id, kind, old_path, path FROM feed
		WHERE (kind = ? OR (kind = ? AND item_type = ?)) AND time >= ? ORDER BY time, id`,
		KindMoved, KindDeleted, wiki.TypeSection, s.now().Add(-Retention).UnixMilli())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			ev   feedEvent
			kind string
		)
		if err = rows.Scan(&ev.time, &ev.id, &kind, &ev.oldPath, &ev.newPath); err != nil {
			return nil, err
		}
		ev.deleted = kind == KindDeleted
		v.events = append(v.events, ev)
	}
	return v, rows.Err()
}

// after is the index of the first event after an entry
func (v *feedVisibility) after(e Entry) int {
	at := e.Time.UnixMilli()
	i, _ := slices.BinarySearchFunc(v.events, e, func(ev feedEvent, _ Entry) int {
		if ev.time != at {
			return cmp.Compare(ev.time, at)
		}
		return cmp.Compare(ev.id, e.ID)
	})
	if i < len(v.events) && v.events[i].id == e.ID {
		i++
	}
	return i
}

// hidden reports whether the entry is outside the audience of the viewer. A move is shown if its
// old or its new place is visible.
func (v *feedVisibility) hidden(e Entry) bool {
	if len(v.live) == 0 && len(v.deleted) == 0 {
		return false
	}
	from := v.after(e)
	if e.Kind == KindDeleted && e.ItemType == wiki.TypeSection && from > 0 && v.events[from-1].id == e.ID {
		// the deleted section is judged as it was then
		return !v.visibleAt(e.Path, from-1, from)
	}
	if v.visibleFrom(e.Path, from) {
		return false
	}
	if e.OldPath == "" {
		return true
	}
	// at its old place the item keeps its own setting, which moved with it; above it decides
	// the section it left
	if p, end := v.locate(e.Path, from); v.hasSetting(p, end) {
		return !v.visibleAt(p, end, end+1)
	}
	return !v.visibleFrom(parentPath(e.OldPath), from)
}

// locate follows a path from the event at index from through the later moves. It returns the
// path of today and -1, or, if a section deletion ended it, its path then and the index of
// that deletion.
func (v *feedVisibility) locate(p string, from int) (string, int) {
	for i := from; i < len(v.events); i++ {
		ev := v.events[i]
		if ev.deleted {
			if wiki.IsInside(p, ev.newPath) {
				return p, i
			}
		} else if moved, ok := wiki.MovePath(p, ev.oldPath, ev.newPath); ok {
			p = moved
		}
	}
	return p, -1
}

// setting returns the setting at a path today (end -1) or when the deletion at end happened
func (v *feedVisibility) setting(p string, end int) (FeedAudience, bool) {
	if end < 0 {
		a, ok := v.live[p]
		return a, ok
	}
	a, ok := v.deleted[deletedKey{p, v.events[end].time}]
	return a, ok
}

func (v *feedVisibility) hasSetting(p string, end int) bool {
	_, ok := v.setting(p, end)
	return ok
}

// visibleFrom reports whether the viewer sees an item at a path, as of the event at index
// from: the nearest setting decides, at the path or a section above it
func (v *feedVisibility) visibleFrom(p string, from int) bool {
	p, end := v.locate(p, from)
	return v.visibleAt(p, end, end+1)
}

// visibleAt is visibleFrom for a path already located: today (end -1) or when the deletion at
// end happened. Above a deleted section it goes on with the section that held it, which lived
// on from then (next).
func (v *feedVisibility) visibleAt(p string, end int, next int) bool {
	for {
		if a, ok := v.setting(p, end); ok {
			return v.includes(a)
		}
		if end >= 0 && p == v.events[end].newPath {
			// the top of the deleted section: the section above it lived on
			if p == "" {
				return true
			}
			return v.visibleFrom(parentPath(p), next)
		}
		if p == "" {
			return true
		}
		p = parentPath(p)
	}
}

// parentPath is the path of the section above a path, "" for the root
func parentPath(p string) string {
	if p = path.Dir(p); p == "." {
		return ""
	}
	return p
}

// includes reports whether the viewer is in an audience. Accounts that do not count are left
// out; an audience without anyone left is everyone.
func (v *feedVisibility) includes(a FeedAudience) bool {
	if a.Everyone {
		return true
	}
	counted := 0
	for _, id := range a.AccountIDs {
		if v.counts != nil && !v.counts(id) {
			continue
		}
		if id == v.viewer {
			return true
		}
		counted++
	}
	return counted == 0
}
