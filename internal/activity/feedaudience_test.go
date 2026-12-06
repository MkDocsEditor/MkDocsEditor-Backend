package activity

import (
	"strings"
	"testing"
	"time"
)

// audienceFeed returns the paths of the feed as viewer sees it, oldest first, hidden ones
// marked with a "~" when they are included
func audienceFeed(t *testing.T, s *Store, viewer string, include bool) string {
	t.Helper()
	s.Wait()
	entries, _, err := s.Feed("", 100, FeedFilter{Viewer: viewer, IncludeHidden: include,
		AccountCounts: func(id string) bool { return id != "deleted" }})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		p := e.Path
		if e.Hidden {
			p = "~" + p
		}
		out = append(out, p)
	}
	return strings.Join(out, " ")
}

// record adds an entry a second after the one before. Sections move and are deleted with their
// settings, as the API does it.
func record(s *Store, c *clock, kind string, itemType string, path string, oldPath string) {
	c.advance(time.Second)
	switch {
	case itemType == "section" && kind == KindMoved:
		if _, err := s.RecordSectionMove(oldPath, path, "markus"); err != nil {
			panic(err)
		}
	case itemType == "section" && kind == KindDeleted:
		if _, err := s.RecordSectionDelete(path, "markus"); err != nil {
			panic(err)
		}
	default:
		s.RecordItem(kind, itemType, path, oldPath, "markus")
		s.Wait()
	}
}

// edit records an edit of a document a second after the entry before
func edit(s *Store, c *clock, path string, text string) {
	c.advance(time.Second)
	s.RecordEdit(path, "", text, []string{"markus"})
	s.Wait()
}

func setAudience(t *testing.T, s *Store, path string, everyone bool, ids ...string) {
	t.Helper()
	if _, err := s.SetFeedAudience(path, everyone, ids); err != nil {
		t.Fatal(err)
	}
}

func TestFeedAudienceInheritance(t *testing.T) {
	s, c := newStore(t)
	record(s, c, KindCreated, "document", "public.md", "")
	record(s, c, KindCreated, "document", "Orga/Markus/todo.md", "")
	record(s, c, KindCreated, "document", "Orga/Markus/Programming/go.md", "")
	record(s, c, KindCreated, "document", "Orga/Markus/Shared/list.md", "")
	record(s, c, KindCreated, "section", "Orga/Markus", "")
	record(s, c, KindCreated, "document", "Orga/Markusine/page.md", "")

	setAudience(t, s, "Orga/Markus", false, "markus")
	// the nearest setting wins: a subsection opens up again
	setAudience(t, s, "Orga/Markus/Shared", true)

	all := "public.md Orga/Markus/todo.md Orga/Markus/Programming/go.md Orga/Markus/Shared/list.md Orga/Markus Orga/Markusine/page.md"
	if got := audienceFeed(t, s, "markus", false); got != all {
		t.Errorf("markus sees %q", got)
	}
	if got := audienceFeed(t, s, "anna", false); got != "public.md Orga/Markus/Shared/list.md Orga/Markusine/page.md" {
		t.Errorf("anna sees %q", got)
	}
	if got := audienceFeed(t, s, "anna", true); got != "public.md ~Orga/Markus/todo.md ~Orga/Markus/Programming/go.md Orga/Markus/Shared/list.md ~Orga/Markus Orga/Markusine/page.md" {
		t.Errorf("anna with the hidden ones: %q", got)
	}
	// no viewer: no audience filter
	if got := audienceFeed(t, s, "", false); got != all {
		t.Errorf("without a viewer: %q", got)
	}

	// accounts that do not count are left out; an audience without anyone left is everyone
	setAudience(t, s, "Orga/Markus/Programming", false, "deleted")
	if got := audienceFeed(t, s, "anna", false); !strings.Contains(got, "Programming/go.md") {
		t.Errorf("an audience of only deleted accounts hides: %q", got)
	}
	if changed, _ := s.SetFeedAudience("Orga/Markus/Programming", false, []string{"deleted"}); changed {
		t.Error("the same setting changed something")
	}

	// removed: the subsection inherits again
	if removed, err := s.RemoveFeedAudience("Orga/Markus/Shared"); err != nil || !removed {
		t.Fatalf("remove: %v %v", removed, err)
	}
	if got := audienceFeed(t, s, "anna", false); got != "public.md Orga/Markus/Programming/go.md Orga/Markusine/page.md" {
		t.Errorf("anna after the removal: %q", got)
	}
	audiences, err := s.FeedAudiences()
	if err != nil || len(audiences) != 2 || audiences[0].Path != "Orga/Markus" || audiences[0].AccountIDs[0] != "markus" {
		t.Errorf("audiences = %+v, %v", audiences, err)
	}
}

func TestFeedAudienceMoves(t *testing.T) {
	s, c := newStore(t)
	record(s, c, KindCreated, "document", "Private/old.md", "")
	setAudience(t, s, "Private", false, "markus")

	// the section moves: the setting follows, and the older entries stay hidden at their old path
	c.advance(time.Second)
	if moved, err := s.RecordSectionMove("Private", "Archive/Private", "markus"); err != nil || !moved {
		t.Fatalf("move: %v %v", moved, err)
	}
	record(s, c, KindCreated, "document", "Archive/Private/new.md", "")
	// a new section at the old path is not hidden
	record(s, c, KindCreated, "document", "Private/other.md", "")
	if got := audienceFeed(t, s, "anna", true); got != "~Private/old.md ~Archive/Private ~Archive/Private/new.md Private/other.md" {
		t.Errorf("after the section move: %q", got)
	}

	// a page moved out of the hidden section: the move shows, and so does its older history,
	// since it is public now
	record(s, c, KindMoved, "document", "Public/new.md", "Archive/Private/new.md")
	// a page moved in: the move shows (its old path is visible), its older history is hidden
	record(s, c, KindCreated, "document", "Public/secret.md", "")
	record(s, c, KindMoved, "document", "Archive/Private/secret.md", "Public/secret.md")
	if got := audienceFeed(t, s, "anna", true); got != "~Private/old.md ~Archive/Private Archive/Private/new.md Private/other.md Public/new.md ~Public/secret.md Archive/Private/secret.md" {
		t.Errorf("after the page moves: %q", got)
	}
}

func TestFeedAudienceDeletedSection(t *testing.T) {
	s, c := newStore(t)
	record(s, c, KindCreated, "document", "Private/Sub/page.md", "")
	setAudience(t, s, "Private", false, "markus")
	setAudience(t, s, "Private/Sub", true)
	record(s, c, KindCreated, "document", "Private/hidden.md", "")

	// deleted: the setting still hides what happened before, including the deletion itself
	c.advance(time.Second)
	if had, err := s.RecordSectionDelete("Private", "markus"); err != nil || !had {
		t.Fatalf("delete: %v %v", had, err)
	}
	if audiences, _ := s.FeedAudiences(); len(audiences) != 0 {
		t.Errorf("a deleted section still has a setting: %+v", audiences)
	}
	// a new section at the same path starts as everyone
	record(s, c, KindCreated, "section", "Private", "")
	record(s, c, KindCreated, "document", "Private/new.md", "")
	if got := audienceFeed(t, s, "anna", true); got != "Private/Sub/page.md ~Private/hidden.md ~Private Private Private/new.md" {
		t.Errorf("after the deletion: %q", got)
	}
	// it can have its own setting, which leaves the older entries to the old one
	setAudience(t, s, "Private", false, "anna")
	if got := audienceFeed(t, s, "anna", true); got != "Private/Sub/page.md ~Private/hidden.md ~Private Private Private/new.md" {
		t.Errorf("with a setting of the new section: %q", got)
	}
	if got := audienceFeed(t, s, "markus", true); got != "Private/Sub/page.md Private/hidden.md Private ~Private ~Private/new.md" {
		t.Errorf("markus: %q", got)
	}

	// the setting of a deleted section ends with the feed retention
	c.advance(Retention + time.Hour)
	s.cleanup()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM feed_audiences WHERE deleted_at > 0`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d old settings of deleted sections, %v", n, err)
	}
}

// A path used again by another section does not mix up their histories
func TestFeedAudienceReusedPaths(t *testing.T) {
	t.Run("a deleted section's setting does not hide a section renamed to its path", func(t *testing.T) {
		s, c := newStore(t)
		edit(s, c, "Public/doc.md", "public")
		setAudience(t, s, "Secret", false, "markus")
		record(s, c, KindDeleted, "section", "Secret", "")
		record(s, c, KindMoved, "section", "Secret", "Public")
		if got := audienceFeed(t, s, "anna", true); got != "Public/doc.md ~Secret Secret" {
			t.Errorf("anna: %q", got)
		}
	})
	t.Run("a deleted subsection that was open does not open up a section renamed to its path", func(t *testing.T) {
		s, c := newStore(t)
		setAudience(t, s, "H", false, "markus")
		setAudience(t, s, "H/Open", true)
		edit(s, c, "H/Y/secret.md", "secret")
		record(s, c, KindDeleted, "section", "H/Open", "")
		record(s, c, KindMoved, "section", "H/Open", "H/Y")
		if got := audienceFeed(t, s, "anna", true); got != "~H/Y/secret.md H/Open ~H/Open" {
			t.Errorf("anna: %q", got)
		}
	})
	t.Run("a new section with a setting does not hide the history of the deleted one", func(t *testing.T) {
		s, c := newStore(t)
		edit(s, c, "Trip/a.md", "plans")
		record(s, c, KindDeleted, "section", "Trip", "")
		record(s, c, KindCreated, "section", "Trip", "")
		edit(s, c, "Trip/b.md", "new plans")
		setAudience(t, s, "Trip", false, "markus")
		if got := audienceFeed(t, s, "anna", true); got != "Trip/a.md Trip ~Trip ~Trip/b.md" {
			t.Errorf("anna: %q", got)
		}
	})
	t.Run("the section above a deleted section is followed to where it is today", func(t *testing.T) {
		s, c := newStore(t)
		setAudience(t, s, "A", false, "markus")
		edit(s, c, "A/S/page.md", "text")
		record(s, c, KindDeleted, "section", "A/S", "")
		record(s, c, KindMoved, "section", "B", "A")
		record(s, c, KindCreated, "section", "A", "")
		if got := audienceFeed(t, s, "anna", true); got != "~A/S/page.md ~A/S ~B A" {
			t.Errorf("anna: %q", got)
		}
	})
}

// A section move is written after the entries queued before it, so an entry of a page in the
// section from the same millisecond follows the move
func TestFeedAudienceMoveAfterQueuedEntries(t *testing.T) {
	s, _ := newStore(t)
	setAudience(t, s, "A", false, "markus")
	release := make(chan struct{})
	s.enqueue(func() { <-release })
	s.RecordItem(KindCreated, "document", "A/new.md", "", "markus")
	done := make(chan error)
	go func() {
		_, err := s.RecordSectionMove("A", "B", "markus")
		done <- err
	}()
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := audienceFeed(t, s, "anna", true); got != "~A/new.md ~B" {
		t.Errorf("anna: %q", got)
	}
}
