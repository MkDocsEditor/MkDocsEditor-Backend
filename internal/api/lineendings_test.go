package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/auth"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/collab"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/gitstore"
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
	oldRevision := collab.FormatRevision(doc.Heads())
	e.writeFile("guide/setup.md", crlf)
	e.start()
	eventLog := &lockedBuffer{}
	e.ss.SetEventLog(eventLog)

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

	// a change of the server, no external change, and nothing in the feed
	for _, ev := range syncEvents(t, eventLog) {
		if ev.Kind == collab.SyncEventExternalChange {
			t.Errorf("the migration logged an external change: %+v", ev)
		}
	}
	a.mu.Lock()
	for actor, user := range a.actors {
		if user == collab.ActorUserDisk {
			t.Errorf("the migration made a change of the disk actor %s", actor)
		}
	}
	a.mu.Unlock()
	time.Sleep(3 * e.ss.FlushDelay)
	if feed := e.feed("alice", ""); len(feed.Entries) != 0 {
		t.Errorf("the migration made feed entries: %+v", feed.Entries)
	}

	// the changes since a revision from before the migration: none, the old text is compared as LF
	var changes ChangesResponse
	if err = json.Unmarshal(e.do(http.MethodGet, "/document/"+id+"/changes/?since="+oldRevision, "alice").bytes(), &changes); err != nil {
		t.Fatal(err)
	}
	if len(changes.Hunks) != 0 {
		t.Errorf("changes since the old revision %+v", changes.Hunks)
	}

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

	// edits based on a revision from before the migration are placed on its LF text
	token := e.appToken("bob", "claude", auth.ScopeWrite)
	expectCode(t, e.doToken(http.MethodPost, "/document/"+id+"/edits/", token, map[string]any{
		"baseRevision": oldRevision,
		"edits":        []map[string]string{{"old": "Some text.\nfirst\nsecond", "new": "Some text.\nfirst\nsecond\nthird"}},
	}), http.StatusOK, "")
	want += "\nthird"
	if got := e.serverText("guide/setup.md"); got != want {
		t.Fatalf("text after the edit on an old revision %q", got)
	}
	// and so is a whole text written on it: the lone "\r" does not become two line breaks
	expectCode(t, e.doToken(http.MethodPut, "/document/"+id+"/content/", token, map[string]any{
		"baseRevision": oldRevision, "content": strings.Replace(setupText, "# Setup", "# Setup X", 1) + "first\nsecond",
	}), http.StatusOK, "")
	want = strings.Replace(want, "# Setup", "# Setup X", 1)
	a.waitFor("the write on an old revision", func() bool { return a.textLocked() == want })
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

// A page committed with CRLF: opening it changes neither the file nor git, and blame, the diff
// to the current text and the changes since a CRLF text compare it as LF
func TestCRLFCommittedPage(t *testing.T) {
	e := newGitEnv(t, gitstore.CommitterOptions{AfterLeave: 50 * time.Millisecond})
	rel := "guide/setup.md"
	id := e.docID(rel)
	crlf := strings.ReplaceAll(setupText, "\n", "\r\n")
	e.writeFile(rel, crlf)
	e.git0("commit", "-q", "-am", "CRLF")

	a := newTestClient(t, e, "alice")
	a.connect(id)
	if a.text() != setupText {
		t.Fatalf("text %q", a.text())
	}
	a.disconnect()
	eventually(t, "the document to be unloaded", func() bool { return e.ss.Stats().LoadedDocuments == 0 })
	time.Sleep(200 * time.Millisecond)
	if got := e.readFile(rel); got != crlf {
		t.Errorf("opening the page changed the file: %q", got)
	}
	if got := e.commits(); got[0] != "CRLF" {
		t.Errorf("opening the page made a commit: %v", got)
	}

	// blame: every line is committed
	r := e.do(http.MethodGet, "/document/"+id+"/blame/", "carol")
	var blame BlameResponse
	if err := json.Unmarshal(r.bytes(), &blame); err != nil || r.Code != http.StatusOK {
		t.Fatalf("blame %d %s", r.Code, r.Body.String())
	}
	if len(blame.Blocks) == 0 {
		t.Fatal("blame has no blocks")
	}
	for _, b := range blame.Blocks {
		if b.Pending {
			t.Errorf("blame: lines %d-%d pending", b.Start, b.End)
		}
	}

	// the diff of the CRLF commit to the current text is empty
	h := e.history(id)
	r = e.do(http.MethodGet, "/document/"+id+"/history/diff/?format=json&from="+h[0].Revision, "carol")
	var diff HistoryDiffResponse
	if err := json.Unmarshal(r.bytes(), &diff); err != nil || r.Code != http.StatusOK {
		t.Fatalf("diff %d %s", r.Code, r.Body.String())
	}
	if len(diff.Hunks) != 0 {
		t.Errorf("diff to current %+v", diff.Hunks)
	}

	// seen as CRLF before the text was normalized: no changes, over REST and MCP
	_, revision := e.readContent(id, e.appToken("alice", "reader", auth.ScopeRead))
	alice := e.authn.UserByUsername("alice")
	if _, err := e.ss.Activity().SetSeen(alice.ID, rel, revision, crlf); err != nil {
		t.Fatal(err)
	}
	var changes ChangesResponse
	if err := json.Unmarshal(e.do(http.MethodGet, "/document/"+id+"/changes/", "alice").bytes(), &changes); err != nil {
		t.Fatal(err)
	}
	if changes.Since == nil || len(changes.Hunks) != 0 {
		t.Errorf("changes since a CRLF text: %+v", changes)
	}
	tok, token, err := e.authn.CreateAppToken(alice, "claude", auth.ScopeRead, 0, auth.RequestInfo{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.ss.Activity().SetSeen("token:"+tok.ID, rel, revision, crlf); err != nil {
		t.Fatal(err)
	}
	out, failed := callTool(t, e.mcpSession(token), "changes_since", map[string]any{"document": rel})
	if failed || !strings.HasSuffix(out, "no changes") {
		t.Errorf("changes_since = %q", out)
	}
}
