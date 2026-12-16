package wiki

import "strings"

// NormalizeLineEndings turns CRLF ("\r\n") and lone CR ("\r") into LF ("\n").
//
// The text of a document in the editor never holds "\r": CodeMirror in the web editor counts
// "\r\n" as one character where Automerge counts two, so every position after a CRLF would be
// off by one. Every way text gets into a sync document (the file on disk, the content API,
// MCP, restores) goes through this function, and so does every text from git or the disk
// that is compared with the live text (history, blame, changes since). It is for the text of
// markdown documents only, never for resources.
func NormalizeLineEndings(s string) string {
	if !strings.Contains(s, "\r") {
		return s
	}
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}
