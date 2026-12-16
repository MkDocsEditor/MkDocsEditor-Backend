package gitstore

import (
	"slices"
	"testing"
)

// The committed text is diffed with the LF live text: a CRLF line stays one line, a lone CR
// splits a line in two, both with the commit of the git line
func TestNormalizeBlame(t *testing.T) {
	a, b, c := BlameLine{Revision: "a"}, BlameLine{Revision: "b"}, BlameLine{Revision: "c"}
	text, lines := normalizeBlame("one\r\ntwo\rhalf\r\nthree", []BlameLine{a, b, c})
	if text != "one\ntwo\nhalf\nthree" {
		t.Errorf("text %q", text)
	}
	if want := []BlameLine{a, b, b, c}; !slices.Equal(lines, want) {
		t.Errorf("lines %v, want %v", lines, want)
	}

	text, lines = normalizeBlame("lf\n", []BlameLine{a})
	if text != "lf\n" || !slices.Equal(lines, []BlameLine{a}) {
		t.Errorf("LF text changed: %q %v", text, lines)
	}
}
