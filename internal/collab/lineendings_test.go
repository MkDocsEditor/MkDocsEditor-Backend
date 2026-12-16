package collab

import (
	"slices"
	"testing"

	automerge "github.com/automerge/automerge-go"
)

func TestNormalizeEdits(t *testing.T) {
	edits := []TextEdit{{Old: "a\r\nb", New: "c\rd"}}
	got := normalizeEdits(edits)
	if got[0] != (TextEdit{Old: "a\nb", New: "c\nd"}) {
		t.Errorf("normalizeEdits = %+v", got)
	}
	if edits[0].Old != "a\r\nb" {
		t.Error("normalizeEdits changed the edits of the caller")
	}
}

// removeCarriageReturns touches only the "\r": a concurrent delete of anything else stays
// deleted after the merge, nothing is inserted again
func TestRemoveCarriageReturnsKeepsOtherCharacters(t *testing.T) {
	for _, c := range []struct {
		name     string
		text     string
		del      [2]int // what a concurrent edit deletes: position and count
		want     string // after the normalization alone
		afterDel string // after the merge with the concurrent delete
	}{
		{"blank lines", "x\r\n\r\n\r\ny", [2]int{1, 6}, "x\n\n\ny", "xy"},
		{"blank lines, one deleted", "x\r\n\r\n\r\ny", [2]int{3, 2}, "x\n\n\ny", "x\n\ny"},
		{"lone CR", "a\rb\rc\r", [2]int{2, 1}, "a\nb\nc\n", "a\n\nc\n"},
		{"mixed", "a\r\nb\rc😀\r\n", [2]int{3, 1}, "a\nb\nc😀\n", "a\n\nc😀\n"},
		{"CR before CRLF", "a\r\r\nb", [2]int{4, 1}, "a\n\nb", "a\n\n"},
	} {
		doc := automerge.New()
		if err := doc.Path(ContentKey).Set(automerge.NewText(c.text)); err != nil {
			t.Fatal(err)
		}
		if _, err := doc.Commit("import"); err != nil {
			t.Fatal(err)
		}
		other, err := doc.Fork()
		if err != nil {
			t.Fatal(err)
		}
		if err = other.Path(ContentKey).Text().Delete(c.del[0], c.del[1]); err != nil {
			t.Fatal(err)
		}
		if _, err = other.Commit("delete"); err != nil {
			t.Fatal(err)
		}

		if err = removeCarriageReturns(doc.Path(ContentKey).Text(), c.text); err != nil {
			t.Fatal(err)
		}
		if _, err = doc.Commit("normalize"); err != nil {
			t.Fatal(err)
		}
		if got, _ := ContentText(doc); got != c.want {
			t.Errorf("%s: normalized %q, want %q", c.name, got, c.want)
		}
		if _, err = doc.Merge(other); err != nil {
			t.Fatal(err)
		}
		if got, _ := ContentText(doc); got != c.afterDel {
			t.Errorf("%s: merged %q, want %q", c.name, got, c.afterDel)
		}
	}
}

func TestRawPositions(t *testing.T) {
	got := rawPositions("a\r\nb\rc😀\r\n")
	// normalized: a \n b \n c 😀 \n
	want := []int{0, 1, 3, 4, 5, 6, 7, 9}
	if !slices.Equal(got, want) {
		t.Errorf("rawPositions = %v, want %v", got, want)
	}
}

// splices placed on the normalized text apply to the text with "\r" at the right places
func TestApplyNormalizedSplices(t *testing.T) {
	raw := "one\r\ntwo\r\nthree\rfour"
	doc := automerge.New()
	if err := doc.Path(ContentKey).Set(automerge.NewText(raw)); err != nil {
		t.Fatal(err)
	}
	// on "one\ntwo\nthree\nfour": delete "\ntwo", then insert "!" after "three"
	splices := []splice{{pos: 3, del: 4}, {pos: 9, insert: "!"}}
	applied, err := applyNormalizedSplices(doc.Path(ContentKey).Text(), raw, splices)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := ContentText(doc); got != "one\r\nthree!\rfour" {
		t.Errorf("text %q", got)
	}
	if want := []splice{{pos: 3, del: 5}, {pos: 10, insert: "!"}}; !slices.Equal(applied, want) {
		t.Errorf("applied %+v, want %+v", applied, want)
	}
}
