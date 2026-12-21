package api

import (
	"encoding/base64"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/collab"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/gitstore"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/reservations"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
	automerge "github.com/automerge/automerge-go"
)

// newClientPage creates a page as a client does offline: its actor creates content with the text
func newClientPage(t *testing.T, actor string, text string) *automerge.Doc {
	t.Helper()
	doc := automerge.New()
	if err := doc.SetActorID(actor); err != nil {
		t.Fatal(err)
	}
	if err := doc.Path(collab.ContentKey).Set(automerge.NewText(text)); err != nil {
		t.Fatal(err)
	}
	if _, err := doc.Commit("create"); err != nil {
		t.Fatal(err)
	}
	return doc
}

// pageItem is the registration of a page created offline
func pageItem(id string, path string, doc *automerge.Doc, documents ...reservations.DocumentLink) reservations.Item {
	return reservations.Item{ReservationID: id, Type: wiki.TypeDocument, Path: path,
		DocumentState: base64.StdEncoding.EncodeToString(doc.Save()), Documents: documents}
}

// folderItem is the registration of a folder created offline
func folderItem(id string, path string) reservations.Item {
	return reservations.Item{ReservationID: id, Type: wiki.TypeSection, Path: path}
}

func headsOf(doc *automerge.Doc) []string {
	var out []string
	for _, h := range doc.Heads() {
		out = append(out, h.String())
	}
	return out
}

// adopt re-keys a client's local copy of a page with the answer of its registration, as clients
// do, and connects it
func (c *testClient) adopt(doc *automerge.Doc, res *reservations.Result) {
	c.t.Helper()
	c.mu.Lock()
	c.doc, c.epoch = doc, res.Epoch
	c.mu.Unlock()
	c.connect(res.ID)
}

// The server adopts a page as it is: the heads of the sent bytes, a new epoch, the file with its
// text, a commit. A client re-keyed with the answer syncs without a rebase and without
// duplicated text, and initial-content has the uuid. A repeated registration answers the same.
func TestOfflinePageAdoption(t *testing.T) {
	e := newGitEnv(t, gitstore.CommitterOptions{AfterLeave: time.Hour})
	events := dialEvents(t, e, "alice", false)
	b := newTestClient(t, e, "bob")
	text := "---\ntitle: Beete\n---\n\n# Beete\n"
	doc := newClientPage(t, b.actorID, text)
	// more edits offline
	if err := doc.Path(collab.ContentKey).Text().Append("Tomaten\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := doc.Commit("edit"); err != nil {
		t.Fatal(err)
	}
	text += "Tomaten\n"
	id := newReservationID(t)
	res := e.register("bob", pageItem(id, "garten/beete.md", doc))[0]
	if res.State != reservations.StateDone || res.Path != "garten/beete.md" || res.Renamed || res.Epoch == "" ||
		!slices.Equal(res.Heads, headsOf(doc)) || res.ID != e.docID("garten/beete.md") {
		t.Fatalf("result %+v", res)
	}
	if got := e.readFile("garten/beete.md"); got != text {
		t.Errorf("file %q", got)
	}
	if got := e.commits()[0]; got != "Create garten/beete.md" {
		t.Errorf("commit %q", got)
	}
	eventually(t, "tree-changed", func() bool { return events.count(collab.MsgTreeChanged) > 0 })

	// someone else opens it: the adopted lineage, no change from disk
	a := newTestClient(t, e, "alice")
	a.connect(res.ID)
	if a.epoch != res.Epoch || !slices.Equal(headsOf(a.doc), res.Heads) || a.text() != text {
		t.Errorf("alice sees epoch %s, heads %v, text %q", a.epoch, headsOf(a.doc), a.text())
	}
	var uuid any
	for _, m := range a.messages {
		if m["type"] == collab.MsgInitialContent {
			uuid = m["uuid"]
		}
	}
	if uuid != id {
		t.Errorf("uuid in initial-content = %v, want %s", uuid, id)
	}

	// the creator, re-keyed, syncs its later edits without duplicating the text
	if err := doc.Path(collab.ContentKey).Text().Append("Gurken\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := doc.Commit("edit after the registration"); err != nil {
		t.Fatal(err)
	}
	b.adopt(doc, res)
	want := text + "Gurken\n"
	eventually(t, "the edit after the registration", func() bool { return e.serverText("garten/beete.md") == want })
	b.settle()
	if got := b.text(); got != want {
		t.Errorf("client text %q", got)
	}
	a.waitFor("alice gets the edit", func() bool { return a.textLocked() == want })

	// a lost answer: the same answer again, with the heads adopted first
	again := e.register("bob", pageItem(id, "garten/beete.md", doc))[0]
	if again.State != reservations.StateDone || again.Path != res.Path || again.Epoch != res.Epoch || !slices.Equal(again.Heads, res.Heads) {
		t.Errorf("repeated registration %+v", again)
	}
	// another account's id
	if r := e.register("alice", pageItem(id, "garten/other.md", newClientPage(t, a.actorID, "x\n")))[0]; r.Reason != reservations.ReasonForeignReservation {
		t.Errorf("alice with bob's id: %+v", r)
	}

	// after a move of the page, the repeated registration answers where it is
	if rec := e.doBody(http.MethodPost, "/section/", "alice", `{"parent":"`+wiki.RootSectionID+`","name":"haus"}`); rec.Code != http.StatusOK {
		t.Fatalf("POST /section/: %d", rec.Code)
	}
	e.postMove("alice", collab.MoveRequest{Type: wiki.TypeDocument, ID: res.ID, Parent: e.docID("haus")})
	moved := e.register("bob", pageItem(id, "garten/beete.md", doc))[0]
	if moved.Path != "haus/beete.md" || moved.ID != e.docID("haus/beete.md") || moved.Epoch != res.Epoch {
		t.Errorf("after the move %+v", moved)
	}
}

// A page name that is taken gives -2, and the client's links to the page from its other pages
// follow; a file of the same call names the page by its uuid
func TestOfflinePageTakenName(t *testing.T) {
	e := newSyncEnv(t)
	e.putOnDisk("garten/neu.md", "# Neu von Anna\n")
	e.writeFile("garten/beete.md", "# Beete\n")
	e.tm.CreateItemTree()
	b := newTestClient(t, e, "bob")
	b.connect(e.docID("garten/beete.md"))
	b.appendText("[Neu](neu.md)\n")
	eventually(t, "the link on the server", func() bool { return strings.HasSuffix(e.serverText("garten/beete.md"), "[Neu](neu.md)\n") })

	pageID, fileID := newReservationID(t), newReservationID(t)
	page := newClientPage(t, automerge.NewActorID(), "# Neu\n![Bild](bild.png)\n")
	link := reservations.DocumentLink{ID: e.docID("garten/beete.md"), Epoch: b.epoch, ActorID: b.actorID, Path: "garten/beete.md", Destination: "neu.md"}
	bild := []byte("bob's picture")
	results := e.register("bob",
		fileItem(fileID, "garten/bild.png", bild, reservations.DocumentLink{UUID: pageID, ActorID: page.ActorID(), Path: "garten/neu.md", Destination: "bild.png"}),
		pageItem(pageID, "garten/neu.md", page, link))
	if r := results[1]; r.State != reservations.StateDone || r.Path != "garten/neu-2.md" || !r.Renamed {
		t.Fatalf("page %+v", r)
	}
	if r := results[0]; r.State != reservations.StateRegistered || r.Path != "garten/bild.png" {
		t.Fatalf("file %+v", r)
	}
	if got := e.readFile("garten/neu.md"); got != "# Neu von Anna\n" {
		t.Errorf("Anna's page %q", got)
	}
	b.waitFor("the link to the renamed page", func() bool { return b.textLocked() == "# Beete\n[Neu](neu-2.md)\n" })
	e.upload("bob", fileID, bild)
}

// A page that lands in another folder than requested gets its own links rewritten; its links to
// old paths of moved items are repaired at adoption
func TestOfflinePageLinks(t *testing.T) {
	e := newSyncEnv(t)
	e.putOnDisk("garten/bilder/x.png", "x")
	for _, name := range []string{"haus", "ablage"} {
		if rec := e.doBody(http.MethodPost, "/section/", "alice", `{"parent":"`+wiki.RootSectionID+`","name":"`+name+`"}`); rec.Code != http.StatusOK {
			t.Fatalf("POST /section/: %d", rec.Code)
		}
	}
	// while bob is offline, garten moves into haus and the guide's image into ablage
	e.postMove("alice", collab.MoveRequest{Type: wiki.TypeSection, ID: e.docID("garten"), Parent: e.docID("haus")})
	e.postMove("alice", collab.MoveRequest{Type: wiki.TypeResource, ID: e.docID("guide/image.png"), Parent: e.docID("ablage")})

	text := "# Beete\n[Home](../index.md)\n![X](bilder/x.png)\n![Bild](../guide/image.png)\n"
	res := e.register("bob", pageItem(newReservationID(t), "garten/beete.md", newClientPage(t, automerge.NewActorID(), text)))[0]
	if res.State != reservations.StateDone || res.Path != "haus/garten/beete.md" || !res.Renamed {
		t.Fatalf("result %+v", res)
	}
	want := "# Beete\n[Home](../../index.md)\n![X](bilder/x.png)\n![Bild](../../ablage/image.png)\n"
	eventually(t, "the rewritten links", func() bool { return e.readFile("haus/garten/beete.md") == want })
	if _, err := os.Stat(filepath.Join(e.project, "docs", "garten")); !os.IsNotExist(err) {
		t.Errorf("a stray folder garten: %v", err)
	}
}

// Pages that are rejected: invalid states, a foreign actor, a uuid the server has, a bad name;
// a file that names only a rejected page
func TestOfflinePageRejections(t *testing.T) {
	e := newSyncEnv(t)
	alice := newTestClient(t, e, "alice")
	alice.connect(e.docID("index.md"))

	conflict := newClientPage(t, "aa01", "a\n")
	if _, err := conflict.Merge(newClientPage(t, "bb02", "b\n")); err != nil {
		t.Fatal(err)
	}
	usedID := newReservationID(t)
	if err := os.WriteFile(filepath.Join(e.stateDir, "documents", "deleted", usedID+".automerge"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	pageID := newReservationID(t)
	invalid := reservations.Item{ReservationID: newReservationID(t), Type: wiki.TypeDocument, Path: "kaputt.md", DocumentState: "not base64!"}
	results := e.register("bob",
		pageItem(pageID, "konflikt.md", conflict),
		pageItem(newReservationID(t), "fremd.md", newClientPage(t, alice.actorID, "x\n")),
		pageItem(usedID, "alt.md", newClientPage(t, automerge.NewActorID(), "x\n")),
		pageItem(newReservationID(t), "kein-md.txt", newClientPage(t, automerge.NewActorID(), "x\n")),
		invalid,
		fileItem(newReservationID(t), "bild.png", []byte("x"), reservations.DocumentLink{UUID: pageID, ActorID: "cc03", Path: "konflikt.md", Destination: "bild.png"}),
	)
	for i, want := range []string{reservations.ReasonInvalidDocument, reservations.ReasonForeignActor, reservations.ReasonUUIDExists,
		reservations.ReasonInvalidName, reservations.ReasonInvalidDocument, reservations.ReasonPageRejected} {
		if r := results[i]; r.State != reservations.StateRejected || r.Reason != want {
			t.Errorf("item %d: %+v, want %s", i, r, want)
		}
	}
	for _, p := range []string{"konflikt.md", "fremd.md", "alt.md"} {
		if _, err := os.Stat(filepath.Join(e.project, "docs", p)); !os.IsNotExist(err) {
			t.Errorf("%s was created", p)
		}
	}
	// a reservation id that is no canonical UUID is a malformed request
	if rec := e.registerRaw("bob", reservations.RegisterRequest{Items: []reservations.Item{pageItem("../../x", "x.md", conflict)}}); rec.Code != http.StatusBadRequest {
		t.Errorf("reservationId ../../x: %d", rec.Code)
	}
}

// Folders created offline: two people's garten/neu merge, their pages land side by side, the
// second index.md becomes index-2.md; a file at the folder's path renames the folder, and the
// pages and files in it follow, in the same call and in a later call
func TestOfflineFolders(t *testing.T) {
	e := newSyncEnv(t)
	anna := e.register("alice",
		folderItem(newReservationID(t), "garten/neu"),
		pageItem(newReservationID(t), "garten/neu/index.md", newClientPage(t, automerge.NewActorID(), "# Neu\n")))
	if anna[0].State != reservations.StateDone || anna[0].Path != "garten/neu" || anna[0].ID != e.docID("garten/neu") || anna[1].Path != "garten/neu/index.md" {
		t.Fatalf("anna %+v %+v", anna[0], anna[1])
	}
	// bob sends the page first, the server places the folder first
	bob := e.register("bob",
		pageItem(newReservationID(t), "garten/neu/index.md", newClientPage(t, automerge.NewActorID(), "# Bobs Neu\n")),
		pageItem(newReservationID(t), "garten/neu/x.md", newClientPage(t, automerge.NewActorID(), "# X\n")),
		folderItem(newReservationID(t), "garten/neu"))
	if bob[2].Path != "garten/neu" || bob[2].Renamed || bob[0].Path != "garten/neu/index-2.md" || bob[1].Path != "garten/neu/x.md" {
		t.Fatalf("bob %+v %+v %+v", bob[0], bob[1], bob[2])
	}
	if e.readFile("garten/neu/index.md") != "# Neu\n" || e.readFile("garten/neu/index-2.md") != "# Bobs Neu\n" {
		t.Error("the index pages")
	}

	// a file where carol's folder should be: the folder becomes -2, and what she put into it follows
	e.putOnDisk("notizen", "a file")
	picture := []byte("carol's picture")
	carolFolder := newReservationID(t)
	carol := e.register("alice",
		folderItem(carolFolder, "notizen"),
		pageItem(newReservationID(t), "notizen/a.md", newClientPage(t, automerge.NewActorID(), "# A\n")),
		fileItem(newReservationID(t), "notizen/bild.png", picture))
	if carol[0].Path != "notizen-2" || !carol[0].Renamed || carol[1].Path != "notizen-2/a.md" || carol[2].Path != "notizen-2/bild.png" {
		t.Fatalf("carol %+v %+v %+v", carol[0], carol[1], carol[2])
	}
	later := e.register("alice", pageItem(newReservationID(t), "notizen/b.md", newClientPage(t, automerge.NewActorID(), "# B\n")))[0]
	if later.Path != "notizen-2/b.md" {
		t.Errorf("a later page %+v", later)
	}
	// the folder registered again answers the same
	if again := e.register("alice", folderItem(carolFolder, "notizen"))[0]; again.Path != "notizen-2" || again.State != reservations.StateDone {
		t.Errorf("repeated folder %+v", again)
	}
	// another account's items do not follow: for bob, notizen is a file
	if other := e.register("bob", pageItem(newReservationID(t), "notizen/c.md", newClientPage(t, automerge.NewActorID(), "# C\n")))[0]; other.Reason != reservations.ReasonParentIsFile {
		t.Errorf("bob's page in notizen %+v", other)
	}
}
