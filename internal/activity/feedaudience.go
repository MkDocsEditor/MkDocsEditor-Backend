package activity

import (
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

// MoveFeedAudiences changes the paths of the settings of a moved section and the sections below
// it, also those of deleted sections, so they keep matching the paths of the old entries,
// which the feed resolves through the moves. It returns whether a live setting moved.
func (s *Store) MoveFeedAudiences(oldPath string, newPath string) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.Query(`SELECT id, path, deleted_at FROM feed_audiences WHERE path = ? OR (path >= ? AND path < ?)`,
		oldPath, oldPath+"/", oldPath+"0")
	if err != nil {
		return false, err
	}
	type row struct {
		id        int64
		path      string
		deletedAt int64
	}
	var moved []row
	for rows.Next() {
		var r row
		if err = rows.Scan(&r.id, &r.path, &r.deletedAt); err != nil {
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
	live := false
	for _, r := range moved {
		if r.deletedAt == 0 {
			live = true
			// a live setting left at the new path (outside the app) loses against the moved one
			if _, err = tx.Exec(`DELETE FROM feed_audiences WHERE path = ? AND deleted_at = 0 AND id != ?`, r.path, r.id); err != nil {
				return false, err
			}
		}
		if _, err = tx.Exec(`UPDATE feed_audiences SET path = ? WHERE id = ?`, r.path, r.id); err != nil {
			return false, err
		}
	}
	return live, tx.Commit()
}

// DeleteFeedAudiences keeps the settings of a deleted section and the sections below it for the
// entries up to now. A new section at the same path starts without a setting. It returns
// whether a setting was there.
func (s *Store) DeleteFeedAudiences(sectionPath string) (bool, error) {
	var res sql.Result
	var err error
	if sectionPath == "" {
		res, err = s.db.Exec(`UPDATE feed_audiences SET deleted_at = ? WHERE deleted_at = 0`, s.now().UnixMilli())
	} else {
		res, err = s.db.Exec(`UPDATE feed_audiences SET deleted_at = ? WHERE deleted_at = 0 AND (path = ? OR (path >= ? AND path < ?))`,
			s.now().UnixMilli(), sectionPath, sectionPath+"/", sectionPath+"0")
	}
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// feedMove is a move of the feed, to resolve older paths to the paths of today
type feedMove struct {
	time, id         int64
	oldPath, newPath string
}

// feedVisibility decides whether an account sees a feed entry
type feedVisibility struct {
	viewer string
	// live settings by path, and those of deleted sections, oldest deletion first
	live    map[string]FeedAudience
	deleted map[string][]FeedAudience
	// moves, newest first
	moves []feedMove
	// counts reports whether an account in an audience counts; nil: all do
	counts func(accountID string) bool
}

// newFeedVisibility loads the settings and the moves of the feed
func (s *Store) newFeedVisibility(viewer string, counts func(string) bool) (*feedVisibility, error) {
	v := &feedVisibility{viewer: viewer, live: map[string]FeedAudience{}, deleted: map[string][]FeedAudience{}, counts: counts}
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
			v.deleted[a.Path] = append(v.deleted[a.Path], a)
		}
	}
	rows, err := s.db.Query(`SELECT time, id, old_path, path FROM feed WHERE kind = ? AND time >= ? ORDER BY time DESC, id DESC`,
		KindMoved, s.now().Add(-Retention).UnixMilli())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var m feedMove
		if err = rows.Scan(&m.time, &m.id, &m.oldPath, &m.newPath); err != nil {
			return nil, err
		}
		v.moves = append(v.moves, m)
	}
	return v, rows.Err()
}

// hidden reports whether the entry is outside the audience of the viewer. A move is shown if its
// old or its new path is visible.
func (v *feedVisibility) hidden(e Entry) bool {
	if len(v.live) == 0 && len(v.deleted) == 0 {
		return false
	}
	current := v.resolve(e, e.Path)
	if v.visible(current, e.Time) {
		return false
	}
	if e.OldPath == "" {
		return true
	}
	// at its old place the item keeps its own setting, which moved with it; above it decide
	// the sections it left
	if a, ok := v.settingAt(current, e.Time); ok {
		return !v.includes(a)
	}
	return !v.visible(v.resolve(e, parentPath(e.OldPath)), e.Time)
}

// parentPath is the path of the section above a path, "" for the root
func parentPath(p string) string {
	if p = path.Dir(p); p == "." {
		return ""
	}
	return p
}

// resolve maps a path an entry was recorded with to its path today, through the moves after
// the entry
func (v *feedVisibility) resolve(e Entry, p string) string {
	at := e.Time.UnixMilli()
	for i := len(v.moves) - 1; i >= 0; i-- {
		m := v.moves[i]
		if m.time < at || (m.time == at && m.id <= e.ID) {
			continue
		}
		if moved, ok := wiki.MovePath(p, m.oldPath, m.newPath); ok {
			p = moved
		}
	}
	return p
}

// visible reports whether the viewer sees an entry of a time at a path of today: the nearest
// setting decides, at the path itself or a section above it
func (v *feedVisibility) visible(p string, at time.Time) bool {
	for {
		if a, ok := v.settingAt(p, at); ok {
			return v.includes(a)
		}
		if p == "" {
			return true
		}
		p = parentPath(p)
	}
}

// settingAt returns the setting at a path for an entry of a time: that of the section deleted
// first after the entry, else the live one
func (v *feedVisibility) settingAt(p string, at time.Time) (FeedAudience, bool) {
	for _, a := range v.deleted[p] {
		if !a.DeletedAt.Before(at) {
			return a, true
		}
	}
	a, ok := v.live[p]
	return a, ok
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
