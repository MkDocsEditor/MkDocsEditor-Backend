package collab

import (
	"fmt"
	"log"
	"strings"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
	automerge "github.com/automerge/automerge-go"
)

// The text of a sync document never holds "\r" (wiki.NormalizeLineEndings says why). Text that
// enters a document is normalized before; a "\r" that is in a document anyway (saved by an older
// backend, or synced in by a client) is removed by a change of a new server actor, so clients
// converge on it.

// removeCarriageReturns changes text, whose content is current, to its normalized form with
// splices of exactly the "\r": the "\r" of a CRLF is deleted, a lone "\r" is replaced by "\n".
// Nothing else is deleted or inserted again, so concurrent deletes are not undone and the
// authorship of the other characters stays. Positions are code points.
func removeCarriageReturns(text *automerge.Text, current string) error {
	runes := []rune(current)
	var positions []int
	for i, r := range runes {
		if r == '\r' {
			positions = append(positions, i)
		}
	}
	// a CRLF is a "\r" whose next code point is "\n"
	// from the end, so the positions before stay valid
	for i := len(positions) - 1; i >= 0; i-- {
		p := positions[i]
		var err error
		if p+1 < len(runes) && runes[p+1] == '\n' {
			err = text.Delete(p, 1)
		} else {
			err = text.Splice(p, 1, "\n")
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// removeCarriageReturnsLocked removes the "\r" from the text at heads (nil: the current heads),
// which is text, as a change of a new server actor on a fork there, and merges it. It returns
// the heads of that change, whose text is the normalized text. Caller holds mu.
func (ds *docSession) removeCarriageReturnsLocked(heads []automerge.ChangeHash, text string) ([]automerge.ChangeHash, error) {
	fork, err := ds.forkForServerChangeLocked(ActorUserServer, heads...)
	if err != nil {
		return nil, err
	}
	if err = removeCarriageReturns(fork.Path(ContentKey).Text(), text); err != nil {
		return nil, err
	}
	if _, err = fork.Commit("normalize line endings"); err != nil {
		return nil, err
	}
	if _, err = ds.doc.Merge(fork); err != nil {
		return nil, err
	}
	log.Printf("Normalized the line endings of %s", ds.meta.Path)
	return fork.Heads(), nil
}

// normalizeLineEndingsLocked removes "\r" from the current text, if it has any. It reports
// whether it changed the document. Caller holds mu.
func (ds *docSession) normalizeLineEndingsLocked() (bool, error) {
	current, err := ds.text()
	if err != nil || !strings.Contains(current, "\r") {
		return false, err
	}
	if _, err = ds.removeCarriageReturnsLocked(nil, current); err != nil {
		return false, err
	}
	return true, nil
}

// normalizeDiskBaseLocked removes "\r" from the disk base of a document saved by an older
// backend, so a file that differs from it only in its line endings is no external change, and
// an external change is diffed against LF text. The new disk base is the normalization
// change. It reports whether it changed the document. Caller holds mu.
//
// A known limit: a lone "\r" at the disk base gets its "\n" even when a change after the base
// deleted the "\r" (joined the two lines), so those lines are split again. Lone "\r" are rare
// (classic Mac files), and the change only runs once per document.
func (ds *docSession) normalizeDiskBaseLocked() (bool, error) {
	if !strings.Contains(ds.diskBaseText, "\r") {
		return false, nil
	}
	heads, err := ds.removeCarriageReturnsLocked(ds.diskBaseHeads, ds.diskBaseText)
	if err != nil {
		return false, err
	}
	ds.diskBaseText = wiki.NormalizeLineEndings(ds.diskBaseText)
	ds.diskBaseHeads = heads
	ds.meta.DiskBaseHeads = formatHeads(heads)
	return true, nil
}

// rawPositions maps the positions in wiki.NormalizeLineEndings(raw) to positions in raw, in code
// points: index k is where the k-th code point of the normalized text starts in raw (a CRLF is
// one code point there), and the last index is the length of raw.
func rawPositions(raw string) []int {
	runes := []rune(raw)
	out := make([]int, 0, len(runes)+1)
	for r := 0; r < len(runes); r++ {
		out = append(out, r)
		if runes[r] == '\r' && r+1 < len(runes) && runes[r+1] == '\n' {
			r++
		}
	}
	return append(out, len(runes))
}

// applyNormalizedSplices applies splices that were placed on wiki.NormalizeLineEndings(raw) to
// text, whose content is raw: a text at a revision from before the document was normalized
// can still hold "\r". It returns the splices as applied, in the positions of text. A deleted
// line break takes its whole CRLF along. The inserts have no "\r", and the "\r" left are
// removed by the normalization change the edit merges with.
//
// The map from normalized to raw positions is made once from raw and then updated with every
// splice, never derived again from the changed text: a splice can put a "\n" right after a
// lone "\r", and the two would read as one CRLF. Such a lone "\r" is replaced by "\n" in the
// same splice, so it stays a line break of its own. On a base revision from before the
// migration, the migration replaced that "\r" too, so that one line break is doubled after the
// merge: a known limit for a lone "\r" right before an edit on an old revision.
func applyNormalizedSplices(text *automerge.Text, raw string, splices []splice) ([]splice, error) {
	if !strings.Contains(raw, "\r") {
		for _, sp := range splices {
			if err := text.Splice(sp.pos, sp.del, sp.insert); err != nil {
				return nil, err
			}
		}
		return splices, nil
	}
	runes := []rune(raw)
	m := rawPositions(raw)
	out := make([]splice, 0, len(splices))
	for _, sp := range splices {
		if sp.pos < 0 || sp.del < 0 || sp.pos+sp.del > len(m)-1 {
			return nil, fmt.Errorf("a splice at %d deleting %d is outside of the text of %d code points", sp.pos, sp.del, len(m)-1)
		}
		insert := []rune(sp.insert)
		// the code point after the splice, in the text after it
		next := rune(0)
		if len(insert) > 0 {
			next = insert[0]
		} else if end := m[sp.pos+sp.del]; end < len(runes) {
			next = runes[end]
		}
		if before := sp.pos - 1; before >= 0 && next == '\n' && m[sp.pos]-m[before] == 1 && runes[m[before]] == '\r' {
			sp = splice{pos: before, del: sp.del + 1, insert: "\n" + sp.insert}
			insert = append([]rune{'\n'}, insert...)
		}
		start, end := m[sp.pos], m[sp.pos+sp.del]
		applied := splice{pos: start, del: end - start, insert: sp.insert}
		if err := text.Splice(applied.pos, applied.del, applied.insert); err != nil {
			return nil, err
		}
		out = append(out, applied)

		runes = append(append(append(make([]rune, 0, len(runes)-applied.del+len(insert)), runes[:start]...), insert...), runes[end:]...)
		shift := len(insert) - applied.del
		nm := make([]int, 0, len(m)-sp.del+len(insert))
		nm = append(nm, m[:sp.pos]...)
		for i := range insert {
			nm = append(nm, start+i)
		}
		for _, p := range m[sp.pos+sp.del:] {
			nm = append(nm, p+shift)
		}
		m = nm
	}
	return out, nil
}
