package activity

import (
	"database/sql"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// SearchHistoryLimit is the number of search terms kept per account, the newest
	SearchHistoryLimit = 50
	// SearchTombstoneRetention is how long a deleted search term is remembered, so a device
	// that was offline while it was deleted does not bring it back
	SearchTombstoneRetention = 90 * 24 * time.Hour
	// MaxSearchTermLength is the length of the longest search term kept, in characters
	MaxSearchTermLength = 200
)

// SearchTerm is a search term with the time it was used or deleted
type SearchTerm struct {
	Term string
	At   time.Time
}

// SearchHistoryChanges are changes of a device to the search history of an account. Each has
// the time the device made it. A term is in the history if its newest use is later than its
// newest deletion and the newest clear.
type SearchHistoryChanges struct {
	Used    []SearchTerm
	Deleted []SearchTerm
	// ClearedAt removes every term used before it, zero for none
	ClearedAt time.Time
}

// CleanSearchTerm trims a search term and collapses its white space. It returns "" for a term
// that is empty or longer than MaxSearchTermLength.
func CleanSearchTerm(term string) string {
	clean := strings.Join(strings.Fields(term), " ")
	if utf8.RuneCountInString(clean) > MaxSearchTermLength {
		return ""
	}
	return clean
}

// searchTermKey is what makes two terms the same: their letters, regardless of case
func searchTermKey(clean string) string {
	return strings.ToLower(clean)
}

// SearchHistory returns the search terms of an account, the last used first
func (s *Store) SearchHistory(accountID string) ([]SearchTerm, error) {
	rows, err := s.db.Query(`SELECT term, used_at FROM search_history
		WHERE account_id = ? AND used_at > deleted_at
		AND used_at > COALESCE((SELECT cleared_at FROM search_history_cleared WHERE account_id = ?), 0)
		ORDER BY used_at DESC, term_key LIMIT ?`, accountID, accountID, SearchHistoryLimit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	terms := []SearchTerm{}
	for rows.Next() {
		var (
			t  SearchTerm
			at int64
		)
		if err = rows.Scan(&t.Term, &at); err != nil {
			return nil, err
		}
		t.At = time.UnixMilli(at).UTC()
		terms = append(terms, t)
	}
	return terms, rows.Err()
}

// MergeSearchHistory applies the changes of a device to the search history of an account.
// Applying the same changes again changes nothing, so a device may send them until it gets an
// answer. Times in the future count as now: a device clock that is ahead must not keep a term
// on top. Empty and too long terms are skipped. It returns whether the history changed.
func (s *Store) MergeSearchHistory(accountID string, changes SearchHistoryChanges) (bool, error) {
	now := s.now().UnixMilli()
	at := func(t time.Time) int64 {
		if t.IsZero() {
			return now
		}
		return min(t.UnixMilli(), now)
	}

	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	changed := false
	exec := func(query string, args ...any) error {
		res, err := tx.Exec(query, args...)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		changed = changed || n > 0
		return err
	}

	var cleared int64
	if err = tx.QueryRow(`SELECT cleared_at FROM search_history_cleared WHERE account_id = ?`, accountID).Scan(&cleared); err != nil && err != sql.ErrNoRows {
		return false, err
	}
	if !changes.ClearedAt.IsZero() && at(changes.ClearedAt) > cleared {
		cleared = at(changes.ClearedAt)
		if err = exec(`INSERT INTO search_history_cleared (account_id, cleared_at) VALUES (?, ?)
			ON CONFLICT (account_id) DO UPDATE SET cleared_at = excluded.cleared_at`, accountID, cleared); err != nil {
			return false, err
		}
		// the clear covers these: neither a use nor a deletion of them is newer
		if _, err = tx.Exec(`DELETE FROM search_history WHERE account_id = ? AND used_at <= ? AND deleted_at <= ?`,
			accountID, cleared, cleared); err != nil {
			return false, err
		}
	}

	for _, u := range changes.Used {
		term, usedAt := CleanSearchTerm(u.Term), at(u.At)
		if term == "" || usedAt <= cleared {
			continue
		}
		// the newest use wins, with its spelling
		if err = exec(`INSERT INTO search_history (account_id, term_key, term, used_at) VALUES (?, ?, ?, ?)
			ON CONFLICT (account_id, term_key) DO UPDATE SET term = excluded.term, used_at = excluded.used_at
			WHERE excluded.used_at > search_history.used_at`, accountID, searchTermKey(term), term, usedAt); err != nil {
			return false, err
		}
	}
	for _, d := range changes.Deleted {
		term, deletedAt := CleanSearchTerm(d.Term), at(d.At)
		if term == "" || deletedAt <= cleared {
			continue
		}
		if err = exec(`INSERT INTO search_history (account_id, term_key, term, deleted_at) VALUES (?, ?, ?, ?)
			ON CONFLICT (account_id, term_key) DO UPDATE SET deleted_at = excluded.deleted_at
			WHERE excluded.deleted_at > search_history.deleted_at`, accountID, searchTermKey(term), term, deletedAt); err != nil {
			return false, err
		}
	}

	// only the newest terms stay; older ones are forgotten, not deleted
	if _, err = tx.Exec(`DELETE FROM search_history WHERE account_id = ? AND used_at > deleted_at AND term_key NOT IN (
		SELECT term_key FROM search_history WHERE account_id = ? AND used_at > deleted_at
		ORDER BY used_at DESC, term_key LIMIT ?)`, accountID, accountID, SearchHistoryLimit); err != nil {
		return false, err
	}
	return changed, tx.Commit()
}
