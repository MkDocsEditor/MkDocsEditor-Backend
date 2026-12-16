package collab

import (
	"log"
	"strings"
)

// NormalizeLineEndings turns CRLF ("\r\n") and lone CR ("\r") into LF ("\n").
//
// The text of a sync document never holds "\r": CodeMirror in the web editor counts "\r\n" as
// one character where Automerge counts two, so every position after a CRLF would be off by
// one. Every way text gets into a document (the file on disk, the content API, MCP, restores)
// goes through this function. It is for the text of markdown documents only, never for
// resources.
func NormalizeLineEndings(s string) string {
	if !strings.Contains(s, "\r") {
		return s
	}
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

// normalizeLineEndingsLocked removes "\r" from a document that already holds it: the saved
// state of a session from before the text was normalized. It is a change of a new server actor
// like any other, so connected clients converge on it. It reports whether it changed the
// document. Caller holds mu.
func (ds *docSession) normalizeLineEndingsLocked() (bool, error) {
	current, err := ds.text()
	if err != nil {
		return false, err
	}
	normalized := NormalizeLineEndings(current)
	if normalized == current {
		return false, nil
	}
	fork, err := ds.forkForServerChangeLocked(ActorUserServer)
	if err != nil {
		return false, err
	}
	if err = SpliceDiff(fork.Path(ContentKey).Text(), current, normalized); err != nil {
		return false, err
	}
	if _, err = fork.Commit("normalize line endings"); err != nil {
		return false, err
	}
	if _, err = ds.doc.Merge(fork); err != nil {
		return false, err
	}
	log.Printf("Normalized the line endings of %s", ds.meta.Path)
	return true, nil
}
