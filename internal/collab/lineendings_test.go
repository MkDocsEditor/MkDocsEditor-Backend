package collab

import (
	"slices"
	"testing"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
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

// Edits and writes on a base revision from before the migration, as ApplyEdits and
// WriteContent place them, merged with the migration of the live document: the merged text is
// what the agent wanted. A splice that puts a "\n" right after a lone "\r" must not shift the
// splices after it, run past the end, or double the line break of the "\r".
func TestNormalizedSplicesAcrossLoneCR(t *testing.T) {
	merged := func(t *testing.T, raw string, splicesOn func(normalized string) []splice) string {
		t.Helper()
		doc := automerge.New()
		if err := doc.SetActorID("0a0a0a0a"); err != nil {
			t.Fatal(err)
		}
		if err := doc.Path(ContentKey).Set(automerge.NewText(raw)); err != nil {
			t.Fatal(err)
		}
		if _, err := doc.Commit("base"); err != nil {
			t.Fatal(err)
		}
		fork, err := doc.Fork()
		if err != nil {
			t.Fatal(err)
		}
		if err = fork.SetActorID("0c0c0c0c"); err != nil {
			t.Fatal(err)
		}
		// the migration on the live document, by its own actor
		if err = doc.SetActorID("0b0b0b0b"); err != nil {
			t.Fatal(err)
		}
		if err = removeCarriageReturns(doc.Path(ContentKey).Text(), raw); err != nil {
			t.Fatal(err)
		}
		if _, err = doc.Commit("migration"); err != nil {
			t.Fatal(err)
		}
		// the agent's change on the base
		if _, err = applyNormalizedSplices(fork.Path(ContentKey).Text(), raw, splicesOn(wiki.NormalizeLineEndings(raw))); err != nil {
			t.Fatal(err)
		}
		if _, err = fork.Commit("agent"); err != nil {
			t.Fatal(err)
		}
		if _, err = doc.Merge(fork); err != nil {
			t.Fatal(err)
		}
		got, err := ContentText(doc)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	for _, c := range []struct {
		raw   string
		edits []TextEdit
		want  string
	}{
		{"a\rb cdef", []TextEdit{{"a\nb", "a\n\nb"}, {"cd", "cZ"}}, "a\n\nb cZef"},
		{"\rstart", []TextEdit{{"\nstart", "\n\nstart"}}, "\n\nstart"},
		{"x\ry\r\nz", []TextEdit{{"y", "\n"}, {"z", "Z"}}, "x\n\n\nZ"},
		{"end\r", []TextEdit{{"end\n", "end\n\nmore"}}, "end\n\nmore"},
		{"a\rX\ncdef", []TextEdit{{"X\nc", "\nc"}, {"de", "dZ"}}, "a\n\ncdZf"},
		{"a\rX\ncd", []TextEdit{{"X", ""}, {"cd", "cZ"}}, "a\n\ncZ"},
	} {
		got := merged(t, c.raw, func(normalized string) []splice {
			splices, err := placeEdits(normalized, c.edits)
			if err != nil {
				t.Fatal(err)
			}
			return splices
		})
		if got != c.want {
			t.Errorf("edits %q on %q: merged %q, want %q", c.edits, c.raw, got, c.want)
		}
	}
	for _, c := range []struct{ raw, content string }{
		{"a\rX\ncdef\n", "a\n\ncdeZf\n"},
		{"line\rmiddle\nend of text", "line\n\nmiddle\nend of TEXT"},
		{"\r\r", "\n\n\naba"},
	} {
		got := merged(t, c.raw, func(normalized string) []splice { return diffSplices(normalized, c.content) })
		if got != c.content {
			t.Errorf("write %q on %q: merged %q", c.content, c.raw, got)
		}
	}
}

func TestNormalizedSplicesOutOfRange(t *testing.T) {
	doc := automerge.New()
	if err := doc.Path(ContentKey).Set(automerge.NewText("a\rb")); err != nil {
		t.Fatal(err)
	}
	if _, err := applyNormalizedSplices(doc.Path(ContentKey).Text(), "a\rb", []splice{{pos: 2, del: 5}}); err == nil {
		t.Error("a splice past the end applied")
	}
}
