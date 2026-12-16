package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/auth"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/collab"
	automerge "github.com/automerge/automerge-go"
)

// The sync text never holds "\r": CodeMirror counts "\r\n" as one character, Automerge as two,
// so every edit after a CRLF would land one character too early per line (docs/sync-protocol.md).

// A CRLF file is loaded as LF, edits land where they are typed, and the next write makes the
// file LF
func TestSyncCRLFFileIsLoadedAsLF(t *testing.T) {
	e := newSyncEnv(t)
	id := e.docID("guide/setup.md")
	e.writeFile("guide/setup.md", "a\r\nb\r\nc")

	a := newTestClient(t, e, "alice")
	a.connect(id)
	if a.text() != "a\nb\nc" {
		t.Fatalf("initial text %q", a.text())
	}
	// the end of the text, as CodeMirror counts it
	a.insertText(5, "X")
	eventually(t, "the edit on the server", func() bool { return e.serverText("guide/setup.md") == "a\nb\ncX" })
	eventually(t, "the file written as LF", func() bool { return e.readFile("guide/setup.md") == "a\nb\ncX" })
}

// External changes of the file (a git pull) are diffed in as LF; a file that only changed its
// line endings did not change
func TestSyncExternalCRLFChange(t *testing.T) {
	e := newSyncEnv(t)
	id := e.docID("guide/setup.md")
	a := newTestClient(t, e, "alice")
	a.connect(id)

	e.writeFile("guide/setup.md", strings.ReplaceAll(setupText, "\n", "\r\n"))
	e.ss.CheckDisk()
	a.settle()
	if got := e.serverText("guide/setup.md"); got != setupText {
		t.Fatalf("server text after a change of the line endings %q", got)
	}

	e.writeFile("guide/setup.md", "# Setup\r\n\r\nSome text from git.\rWith a lone CR.\r\n")
	e.ss.CheckDisk()
	want := "# Setup\n\nSome text from git.\nWith a lone CR.\n"
	a.waitFor("the disk change", func() bool { return a.textLocked() == want })
	if got := e.serverText("guide/setup.md"); got != want {
		t.Fatalf("server text %q", got)
	}
}

// Content written over REST cannot bring CR back, and the old of an edit matches with CRLF
func TestContentAPINormalizesLineEndings(t *testing.T) {
	e := newSyncEnv(t)
	id := e.docID("guide/setup.md")
	token := e.appToken("bob", "claude", auth.ScopeWrite)
	_, base := e.readContent(id, token)

	r := e.doToken(http.MethodPut, "/document/"+id+"/content/", token, map[string]any{
		"content":      "# Setup\r\n\r\nSome text.\r\nA line.\rAnother line.\r\n",
		"baseRevision": base,
	})
	expectCode(t, r, http.StatusOK, "")
	text, _ := e.readContent(id, token)
	if text != "# Setup\n\nSome text.\nA line.\nAnother line.\n" {
		t.Fatalf("text after PUT %q", text)
	}

	r = e.doToken(http.MethodPost, "/document/"+id+"/edits/", token, map[string]any{
		"edits": []map[string]string{{"old": "Some text.\r\nA line.", "new": "Some text.\r\nAn edited line."}},
	})
	expectCode(t, r, http.StatusOK, "")
	text, _ = e.readContent(id, token)
	if text != "# Setup\n\nSome text.\nAn edited line.\nAnother line.\n" {
		t.Fatalf("text after the edit %q", text)
	}
	eventually(t, "the file", func() bool { return e.readFile("guide/setup.md") == text })
}

// MCP: write_document, edit_document and create_document normalize too
func TestMCPNormalizesLineEndings(t *testing.T) {
	e := newSyncEnv(t)
	id := e.docID("guide/setup.md")
	token := e.appToken("bob", "claude", auth.ScopeWrite)
	s := e.mcpSession(token)

	_, revision := e.readContent(id, token)
	if out, failed := callTool(t, s, "write_document", map[string]any{"document": id, "baseRevision": revision,
		"content": "# Setup\r\n\r\nAgent text.\r\nMore.\r\n"}); failed {
		t.Fatalf("write_document = %q", out)
	}
	if got := e.serverText("guide/setup.md"); got != "# Setup\n\nAgent text.\nMore.\n" {
		t.Fatalf("text after write_document %q", got)
	}

	if out, failed := callTool(t, s, "edit_document", map[string]any{"document": id,
		"edits": []map[string]string{{"old": "Agent text.\r\nMore.", "new": "Agent text.\r\nEven more."}}}); failed {
		t.Fatalf("edit_document = %q", out)
	}
	if got := e.serverText("guide/setup.md"); got != "# Setup\n\nAgent text.\nEven more.\n" {
		t.Fatalf("text after edit_document %q", got)
	}

	out, failed := callTool(t, s, "create_document", map[string]any{"section": "guide", "name": "notes",
		"content": "---\r\ntitle: Notes\r\n---\r\n\r\n# Notes\r\n"})
	if failed {
		t.Fatalf("create_document = %q", out)
	}
	var created mcpCreated
	_ = json.Unmarshal([]byte(out), &created)
	if got := e.serverText(created.Path); got != "---\ntitle: Notes\n---\n\n# Notes\n" {
		t.Fatalf("created text %q", got)
	}
}

// The saved state of a document from before the normalization may hold "\r", at the disk base
// and after it: it is removed as a change when the document loads, and clients converge on it
func TestSyncSavedCarriageReturnsAreNormalized(t *testing.T) {
	e := newSyncEnv(t)
	id := e.docID("guide/setup.md")
	a := newTestClient(t, e, "alice")
	a.connect(id)
	a.settle()
	a.disconnect()
	e.stop()

	// what an older backend saved: a CRLF file at the disk base, and a lone CR typed after it
	store, err := collab.NewStateStore(e.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	meta, data, err := store.Load("guide/setup.md")
	if err != nil || meta == nil {
		t.Fatalf("no saved state: %v", err)
	}
	doc, err := automerge.Load(data)
	if err != nil {
		t.Fatal(err)
	}
	crlf := strings.ReplaceAll(setupText, "\n", "\r\n")
	text := doc.Path(collab.ContentKey).Text()
	if err = collab.SpliceDiff(text, setupText, crlf); err != nil {
		t.Fatal(err)
	}
	if _, err = doc.Commit("old disk base"); err != nil {
		t.Fatal(err)
	}
	meta.DiskBaseHeads = nil
	for _, h := range doc.Heads() {
		meta.DiskBaseHeads = append(meta.DiskBaseHeads, h.String())
	}
	if err = text.Append("first\rsecond"); err != nil {
		t.Fatal(err)
	}
	if _, err = doc.Commit("typed"); err != nil {
		t.Fatal(err)
	}
	if err = store.Save(meta, doc.Save()); err != nil {
		t.Fatal(err)
	}
	e.writeFile("guide/setup.md", crlf)
	e.start()

	want := setupText + "first\nsecond"
	a.connect(id)
	a.waitFor("the normalized text on A", func() bool { return a.textLocked() == want })
	b := newTestClient(t, e, "bob")
	b.connect(id)
	if b.text() != want {
		t.Fatalf("text of a new client %q", b.text())
	}
	if got := e.serverText("guide/setup.md"); got != want {
		t.Fatalf("server text %q", got)
	}
	eventually(t, "the file written as LF", func() bool { return e.readFile("guide/setup.md") == want })

	// a further restart changes nothing
	a.disconnect()
	b.disconnect()
	e.restart()
	a.connect(id)
	a.settle()
	if a.text() != want {
		t.Fatalf("text after another restart %q", a.text())
	}
	time.Sleep(3 * e.ss.FlushDelay)
	if got := e.readFile("guide/setup.md"); got != want {
		t.Fatalf("file after another restart %q", got)
	}
}

// A client that syncs a "\r" in gets it replaced before the text reaches the file
func TestSyncCarriageReturnFromClientIsNormalized(t *testing.T) {
	e := newSyncEnv(t)
	id := e.docID("guide/setup.md")
	a := newTestClient(t, e, "alice")
	a.connect(id)
	a.appendText("first\r\nsecond\rthird")
	want := setupText + "first\nsecond\nthird"
	a.waitFor("the normalized text on A", func() bool { return a.textLocked() == want })
	eventually(t, "the file", func() bool { return e.readFile("guide/setup.md") == want })
}

// A revert of a commit from when the file had CRLF applies to the LF text
func TestRevertOfCRLFCommit(t *testing.T) {
	got, err := revertedText("a\nB\nc\n", "a\r\nb\r\nc\r\n", "a\r\nB\r\nc\r\n")
	if err != nil || got != "a\nb\nc\n" {
		t.Fatalf("revertedText = %q, %v", got, err)
	}
}
