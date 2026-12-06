package activity

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Kinds of feed entries
const (
	KindEdited  = "edited"
	KindCreated = "created"
	KindMoved   = "moved"
	KindDeleted = "deleted"
)

// ErrInvalidCursor is returned for a cursor that this store did not hand out
var ErrInvalidCursor = errors.New("invalid cursor")

// Entry is one entry of the feed
type Entry struct {
	ID       int64
	Time     time.Time
	Kind     string
	ItemType string
	Path     string
	// OldPath is set for moves
	OldPath string
	// Authors are account ids or the pseudo users ":disk" and ":server", in the order they
	// first changed something
	Authors []string
	// Summary is set for edits
	Summary *Summary
	// Hidden is set for an entry outside the feed audience of FeedFilter.Viewer, when the
	// filter includes those
	Hidden bool
}

// RecordEdit records that the server wrote a document: before is the text the file had,
// after the new one. Edits of the same document within EditSession extend the last entry,
// whose summary then compares with the text before the first of them. It never blocks.
func (s *Store) RecordEdit(path string, before string, after string, authors []string) {
	if before == after || len(authors) == 0 {
		return
	}
	at := s.now()
	authors = slices.Clone(authors)
	s.enqueue(func() {
		id, err := s.recordEdit(path, before, after, authors, at)
		if err != nil {
			log.Printf("Unable to record the edit of %s in the feed: %v", path, err)
			return
		}
		s.feedChanged(id)
	})
}

// recordEdit returns the id of the entry it added, changed or removed
func (s *Store) recordEdit(path string, before string, after string, authors []string, at time.Time) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var (
		id         int64
		base       string
		authorJSON string
	)
	err = tx.QueryRow(`SELECT id, base_text, authors FROM feed WHERE path = ? AND kind = ? AND base_text IS NOT NULL AND time >= ?
		ORDER BY time DESC, id DESC LIMIT 1`, path, KindEdited, at.Add(-EditSession).UnixMilli()).Scan(&id, &base, &authorJSON)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// a new session, older ones of this document end
		if _, err = tx.Exec(`UPDATE feed SET base_text = NULL WHERE path = ? AND base_text IS NOT NULL`, path); err != nil {
			return 0, err
		}
		sum := Summarize(before, after)
		res, err := tx.Exec(`INSERT INTO feed (time, kind, item_type, path, authors, lines_added, lines_removed, headings, ranges, text_hash, base_text)
			VALUES (?, ?, 'document', ?, ?, ?, ?, ?, ?, ?, ?)`,
			at.UnixMilli(), KindEdited, path, mustJSON(authors), sum.LinesAdded, sum.LinesRemoved, mustJSON(sum.Headings),
			mustJSON(sum.Ranges), sum.TextHash, before)
		if err != nil {
			return 0, err
		}
		if id, err = res.LastInsertId(); err != nil {
			return 0, err
		}
	case err != nil:
		return 0, err
	case base == after:
		// back to where the session started
		if _, err = tx.Exec(`DELETE FROM feed WHERE id = ?`, id); err != nil {
			return 0, err
		}
	default:
		var known []string
		if err = json.Unmarshal([]byte(authorJSON), &known); err != nil {
			return 0, err
		}
		for _, a := range authors {
			if !slices.Contains(known, a) {
				known = append(known, a)
			}
		}
		sum := Summarize(base, after)
		if _, err = tx.Exec(`UPDATE feed SET time = ?, authors = ?, lines_added = ?, lines_removed = ?, headings = ?, ranges = ?, text_hash = ?
			WHERE id = ?`, at.UnixMilli(), mustJSON(known), sum.LinesAdded, sum.LinesRemoved, mustJSON(sum.Headings),
			mustJSON(sum.Ranges), sum.TextHash, id); err != nil {
			return 0, err
		}
	}
	return id, tx.Commit()
}

// RecordItem records that an item was created, moved or deleted. oldPath is the path before a
// move, author the account that did it. Edit sessions of the items end. It never blocks.
func (s *Store) RecordItem(kind string, itemType string, path string, oldPath string, author string) {
	at := s.now()
	s.enqueue(func() {
		id, err := s.recordItem(kind, itemType, path, oldPath, author, at, nil)
		if err != nil {
			log.Printf("Unable to record that %s was %s in the feed: %v", path, kind, err)
			return
		}
		s.feedChanged(id)
	})
}

// recordItem writes an item entry; also, if not nil, runs in the same transaction
func (s *Store) recordItem(kind string, itemType string, path string, oldPath string, author string, at time.Time,
	also func(tx *sql.Tx, id int64) error) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	// the paths below p sort between p+"/" and p+"0", '0' follows '/'
	for _, p := range []string{path, oldPath} {
		if p == "" {
			continue
		}
		if _, err = tx.Exec(`UPDATE feed SET base_text = NULL WHERE base_text IS NOT NULL AND (path = ? OR (path >= ? AND path < ?))`,
			p, p+"/", p+"0"); err != nil {
			return 0, err
		}
	}
	authors := []string{}
	if author != "" {
		authors = append(authors, author)
	}
	res, err := tx.Exec(`INSERT INTO feed (time, kind, item_type, path, old_path, authors) VALUES (?, ?, ?, ?, ?, ?)`,
		at.UnixMilli(), kind, itemType, path, oldPath, mustJSON(authors))
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if also != nil {
		if err = also(tx, id); err != nil {
			return 0, err
		}
	}
	return id, tx.Commit()
}

// FeedFilter narrows the feed. The zero value keeps every entry.
type FeedFilter struct {
	// Kinds are the kinds to keep, all when empty
	Kinds []string
	// ItemType is "document" or "section", both when empty
	ItemType string
	// Keep decides about the rest, for example by the current tree or by authors; nil keeps all
	Keep func(Entry) bool
	// Viewer leaves out the entries of sections whose feed audience does not include this
	// account; "" for no audience filter
	Viewer string
	// IncludeHidden keeps those entries, with Hidden set
	IncludeHidden bool
	// AccountCounts reports whether an account in an audience counts (unknown and deleted
	// accounts do not); nil: all count
	AccountCounts func(accountID string) bool
}

// Feed returns one page of entries that pass the filter, newest first, and the cursor of the next
// page ("" on the last). The filter is applied before the page is cut, so a page is full as long
// as there are entries.
func (s *Store) Feed(cursor string, limit int, filter FeedFilter) ([]Entry, string, error) {
	beforeTime, beforeID := int64(1<<62), int64(1<<62)
	if cursor != "" {
		var err error
		if beforeTime, beforeID, err = parseCursor(cursor); err != nil {
			return nil, "", err
		}
	}
	query := `SELECT ` + entryColumns + `
		FROM feed WHERE time >= ? AND (time < ? OR (time = ? AND id < ?))`
	args := []any{s.now().Add(-Retention).UnixMilli(), beforeTime, beforeTime, beforeID}
	if filter.ItemType != "" {
		query += ` AND item_type = ?`
		args = append(args, filter.ItemType)
	}
	if len(filter.Kinds) > 0 {
		query += ` AND kind IN (?` + strings.Repeat(`,?`, len(filter.Kinds)-1) + `)`
		for _, k := range filter.Kinds {
			args = append(args, k)
		}
	}
	var visibility *feedVisibility
	if filter.Viewer != "" {
		var err error
		if visibility, err = s.newFeedVisibility(filter.Viewer, filter.AccountCounts); err != nil {
			return nil, "", err
		}
	}
	rows, err := s.db.Query(query+` ORDER BY time DESC, id DESC`, args...)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = rows.Close() }()
	entries := []Entry{}
	for rows.Next() && len(entries) <= limit {
		e, err := scanEntry(rows)
		if err != nil {
			return nil, "", err
		}
		if visibility != nil && visibility.hidden(e) {
			if !filter.IncludeHidden {
				continue
			}
			e.Hidden = true
		}
		if filter.Keep == nil || filter.Keep(e) {
			entries = append(entries, e)
		}
	}
	if err = rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(entries) > limit {
		entries = entries[:limit]
		last := entries[limit-1]
		next = formatCursor(last.Time.UnixMilli(), last.ID)
	}
	return entries, next, nil
}

func formatCursor(at int64, id int64) string {
	return base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("%d.%d", at, id)))
}

func parseCursor(cursor string) (int64, int64, error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return 0, 0, ErrInvalidCursor
	}
	at, id, ok := strings.Cut(string(raw), ".")
	if !ok {
		return 0, 0, ErrInvalidCursor
	}
	t, err1 := strconv.ParseInt(at, 10, 64)
	i, err2 := strconv.ParseInt(id, 10, 64)
	if err1 != nil || err2 != nil {
		return 0, 0, ErrInvalidCursor
	}
	return t, i, nil
}

func mustJSON(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(data)
}

// entryColumns are the columns scanEntry reads
const entryColumns = `id, time, kind, item_type, path, old_path, authors, lines_added, lines_removed, headings, ranges, text_hash`

// scanEntry reads a feed row of entryColumns. Entries recorded before migration 4 have no
// ranges and no text hash.
func scanEntry(row interface{ Scan(...any) error }) (Entry, error) {
	var (
		e                     Entry
		at                    int64
		authors, headings     string
		ranges, textHash      sql.NullString
		linesAdded, linesRemd int
	)
	if err := row.Scan(&e.ID, &at, &e.Kind, &e.ItemType, &e.Path, &e.OldPath, &authors, &linesAdded, &linesRemd, &headings,
		&ranges, &textHash); err != nil {
		return e, err
	}
	e.Time = time.UnixMilli(at).UTC()
	if err := json.Unmarshal([]byte(authors), &e.Authors); err != nil {
		return e, err
	}
	if e.Kind == KindEdited {
		e.Summary = &Summary{LinesAdded: linesAdded, LinesRemoved: linesRemd, TextHash: textHash.String}
		if err := json.Unmarshal([]byte(headings), &e.Summary.Headings); err != nil {
			return e, err
		}
		if ranges.Valid {
			if err := json.Unmarshal([]byte(ranges.String), &e.Summary.Ranges); err != nil {
				return e, err
			}
		}
	}
	return e, nil
}
