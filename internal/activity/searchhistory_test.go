package activity

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func historyTerms(t *testing.T, s *Store, accountID string) string {
	t.Helper()
	terms, err := s.SearchHistory(accountID)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, term := range terms {
		out = append(out, term.Term)
	}
	return strings.Join(out, ",")
}

func merge(t *testing.T, s *Store, accountID string, changes SearchHistoryChanges) bool {
	t.Helper()
	changed, err := s.MergeSearchHistory(accountID, changes)
	if err != nil {
		t.Fatal(err)
	}
	return changed
}

func TestSearchHistoryMerge(t *testing.T) {
	s, c := newStore(t)
	t0 := c.now()
	at := func(minutes int) time.Time { return t0.Add(time.Duration(minutes) * time.Minute) }
	c.advance(time.Hour)

	if !merge(t, s, "a", SearchHistoryChanges{Used: []SearchTerm{{"  monitor's   back ", at(1)}, {"UGREEN", at(2)}, {"", at(3)}}}) {
		t.Fatal("first merge changed nothing")
	}
	if got := historyTerms(t, s, "a"); got != "UGREEN,monitor's back" {
		t.Fatalf("history = %q", got)
	}
	if got := historyTerms(t, s, "b"); got != "" {
		t.Fatalf("another account sees %q", got)
	}
	// the same changes again: nothing changes
	if merge(t, s, "a", SearchHistoryChanges{Used: []SearchTerm{{"UGREEN", at(2)}}}) {
		t.Error("a repeated merge changed the history")
	}
	// the newest use wins, with its spelling; an older use changes nothing
	merge(t, s, "a", SearchHistoryChanges{Used: []SearchTerm{{"Monitor's Back", at(5)}, {"ugreen", at(0)}}})
	if got := historyTerms(t, s, "a"); got != "Monitor's Back,UGREEN" {
		t.Fatalf("after newer use = %q", got)
	}

	// a deletion from an offline device: an older use from another device does not bring it back
	merge(t, s, "a", SearchHistoryChanges{Deleted: []SearchTerm{{"ugreen", at(10)}}})
	merge(t, s, "a", SearchHistoryChanges{Used: []SearchTerm{{"UGREEN", at(8)}}})
	if got := historyTerms(t, s, "a"); got != "Monitor's Back" {
		t.Fatalf("after the deletion = %q", got)
	}
	// a newer use does
	merge(t, s, "a", SearchHistoryChanges{Used: []SearchTerm{{"UGREEN", at(11)}}})
	if got := historyTerms(t, s, "a"); got != "UGREEN,Monitor's Back" {
		t.Fatalf("after a newer use = %q", got)
	}

	// clearing removes what was used before it, later uses stay
	merge(t, s, "a", SearchHistoryChanges{Used: []SearchTerm{{"later", at(30)}}, ClearedAt: at(20)})
	merge(t, s, "a", SearchHistoryChanges{Used: []SearchTerm{{"from before", at(15)}}})
	if got := historyTerms(t, s, "a"); got != "later" {
		t.Fatalf("after the clear = %q", got)
	}

	// a time in the future counts as now
	merge(t, s, "a", SearchHistoryChanges{Used: []SearchTerm{{"future", c.now().Add(24 * time.Hour)}}})
	merge(t, s, "a", SearchHistoryChanges{Used: []SearchTerm{{"now", c.now()}}})
	terms, _ := s.SearchHistory("a")
	if terms[0].At.After(c.now()) {
		t.Errorf("a future time stayed: %v", terms[0].At)
	}

	// composed and decomposed accents are the same term, shown composed
	merge(t, s, "a", SearchHistoryChanges{Used: []SearchTerm{{"Cafe\u0301", at(41)}}})
	merge(t, s, "a", SearchHistoryChanges{Used: []SearchTerm{{"caf\u00e9", at(42)}}})
	if got := historyTerms(t, s, "a"); strings.Count(strings.ToLower(got), "caf") != 1 || !strings.Contains(got, "caf\u00e9") {
		t.Errorf("accents: history = %q", got)
	}

	// too long terms are skipped
	merge(t, s, "a", SearchHistoryChanges{Used: []SearchTerm{{strings.Repeat("x", MaxSearchTermLength+1), at(40)}}})
	if got := historyTerms(t, s, "a"); strings.Contains(got, "xxx") {
		t.Errorf("a too long term was kept: %q", got)
	}
}

func TestSearchHistoryLimitAndTombstones(t *testing.T) {
	s, c := newStore(t)
	t0 := c.now()
	c.advance(time.Hour)
	var used []SearchTerm
	for i := range SearchHistoryLimit + 5 {
		used = append(used, SearchTerm{fmt.Sprintf("term %d", i), t0.Add(time.Duration(i) * time.Second)})
	}
	merge(t, s, "a", SearchHistoryChanges{Used: used, Deleted: []SearchTerm{{"gone", t0}}})
	terms, err := s.SearchHistory("a")
	if err != nil {
		t.Fatal(err)
	}
	if len(terms) != SearchHistoryLimit || terms[0].Term != fmt.Sprintf("term %d", SearchHistoryLimit+4) || terms[len(terms)-1].Term != "term 5" {
		t.Fatalf("history = %d terms, %v ... %v", len(terms), terms[0], terms[len(terms)-1])
	}

	// the tombstone stays for the retention, then it is removed
	count := func() int {
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM search_history WHERE term_key = 'gone'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	s.cleanup()
	if count() != 1 {
		t.Fatal("the tombstone was removed early")
	}
	c.advance(SearchTombstoneRetention)
	s.cleanup()
	if count() != 0 {
		t.Fatal("the old tombstone stayed")
	}
}

// Deletions of terms never used are kept too, but only the newest SearchTombstoneLimit
func TestSearchHistoryTombstoneLimit(t *testing.T) {
	s, c := newStore(t)
	t0 := c.now()
	c.advance(time.Hour)
	tombstones := func() int {
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM search_history WHERE account_id = 'a' AND deleted_at >= used_at`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	merge(t, s, "a", SearchHistoryChanges{Used: []SearchTerm{{"kept", t0}}})
	for batch := range 3 {
		var deleted []SearchTerm
		for i := range 500 {
			n := batch*500 + i
			deleted = append(deleted, SearchTerm{fmt.Sprintf("gone %d", n), t0.Add(time.Duration(n) * time.Millisecond)})
		}
		merge(t, s, "a", SearchHistoryChanges{Deleted: deleted})
	}
	if n := tombstones(); n != SearchTombstoneLimit {
		t.Fatalf("%d tombstones, want %d", n, SearchTombstoneLimit)
	}
	// the newest stay, the oldest are forgotten: an old use brings that term back, not a newer one
	merge(t, s, "a", SearchHistoryChanges{Used: []SearchTerm{{"gone 0", t0.Add(-time.Second)}, {"gone 1499", t0.Add(-time.Second)}}})
	if got := historyTerms(t, s, "a"); got != "kept,gone 0" {
		t.Errorf("history = %q", got)
	}
	// the uses are not counted as tombstones
	if got := historyTerms(t, s, "b"); got != "" {
		t.Errorf("another account = %q", got)
	}
}
