package api

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/auth"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/collab"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/gitstore"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/itemids"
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
func (c *testClient) adopt(doc *automerge.Doc, res *ReservationResult) {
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
	// messages still arrive
	a.mu.Lock()
	epoch, heads := a.epoch, headsOf(a.doc)
	a.mu.Unlock()
	if got := a.text(); epoch != res.Epoch || !slices.Equal(heads, res.Heads) || got != text {
		t.Errorf("alice sees epoch %s, heads %v, text %q", epoch, heads, got)
	}
	if uuid := a.uuidOf(); uuid != id {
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
	link := reservations.DocumentLink{ID: e.docID("garten/beete.md"), ActorID: b.actorID, Path: "garten/beete.md", Destination: "neu.md"}
	bild := []byte("bob's picture")
	results := e.register("bob",
		fileItem(fileID, "garten/bild.png", bild, reservations.DocumentLink{ID: pageID, ActorID: page.ActorID(), Path: "garten/neu.md", Destination: "bild.png"}),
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
		fileItem(newReservationID(t), "bild.png", []byte("x"), reservations.DocumentLink{ID: pageID, ActorID: "cc03", Path: "konflikt.md", Destination: "bild.png"}),
	)
	for i, want := range []string{reservations.ReasonInvalidDocument, reservations.ReasonForeignActor, reservations.ReasonIDExists,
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
	// a reservation id that is no canonical UUID is a malformed item
	if r := e.register("bob", pageItem("../../x", "x.md", conflict))[0]; r.Reason != reservations.ReasonInvalid || r.Field != "reservationId" {
		t.Errorf("reservationId ../../x: %+v", r)
	}
	if e.exists("x.md") {
		t.Error("x.md was created")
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

// More rejected pages: names that leave the folder or are hidden, too many actors, a
// reservationId reused for another type of item; readers and read tokens cannot register
func TestOfflinePageRejectionsMore(t *testing.T) {
	e := newSyncEnv(t)
	actors := newClientPage(t, "aa00", "")
	for i := range 65 {
		if err := actors.SetActorID(fmt.Sprintf("%04x", 0x1000+i)); err != nil {
			t.Fatal(err)
		}
		if err := actors.Path(collab.ContentKey).Text().Append("x"); err != nil {
			t.Fatal(err)
		}
		if _, err := actors.Commit("x"); err != nil {
			t.Fatal(err)
		}
	}
	page := func() *automerge.Doc { return newClientPage(t, automerge.NewActorID(), "x\n") }
	results := e.register("bob",
		pageItem(newReservationID(t), "../x.md", page()),
		pageItem(newReservationID(t), ".x.md", page()),
		pageItem(newReservationID(t), "garten/.x.md", page()),
		pageItem(newReservationID(t), "viele.md", actors),
	)
	for i, want := range []string{reservations.ReasonInvalidName, reservations.ReasonInvalidName, reservations.ReasonInvalidName,
		reservations.ReasonInvalidDocument} {
		if r := results[i]; r.State != reservations.StateRejected || r.Reason != want {
			t.Errorf("item %d: %+v, want %s", i, r, want)
		}
	}
	for _, p := range []string{"../x.md", ".x.md", "garten/.x.md", "viele.md"} {
		if e.exists(p) {
			t.Errorf("%s was created", p)
		}
	}

	// a reservationId used for a folder, then for a page, and for a file, then for a page
	folderID, fileID := newReservationID(t), newReservationID(t)
	e.register("bob", folderItem(folderID, "sammlung"), fileItem(fileID, "bild.png", []byte("x")))
	results = e.register("bob", pageItem(folderID, "sammlung.md", page()), pageItem(fileID, "bild.md", page()))
	for i, r := range results {
		if r.State != reservations.StateRejected || r.Reason != reservations.ReasonChanged {
			t.Errorf("reused id %d: %+v", i, r)
		}
	}
	if e.exists("sammlung.md") || e.exists("bild.md") {
		t.Error("a page was created with a reused id")
	}

	body := reservations.RegisterRequest{Items: []reservations.Item{pageItem(newReservationID(t), "leser.md", page())}}
	if rec := e.registerRaw("carol", body); rec.Code != http.StatusForbidden {
		t.Errorf("a reader: %d", rec.Code)
	}
	if rec := e.doToken(http.MethodPost, "/reservations/", e.appToken("bob", "reader", auth.ScopeRead), body); rec.Code != http.StatusForbidden {
		t.Errorf("a read token: %d", rec.Code)
	}
	if e.exists("leser.md") {
		t.Error("leser.md was created")
	}
}

// A page that was created and deleted since is answered page-deleted, without the id of the page
// someone created at its path later
func TestOfflinePageDeletedSince(t *testing.T) {
	e := newSyncEnv(t)
	id := newReservationID(t)
	doc := newClientPage(t, automerge.NewActorID(), "# Bobs Seite\n")
	res := e.register("bob", pageItem(id, "seite.md", doc))[0]
	if res.State != reservations.StateDone {
		t.Fatalf("register: %+v", res)
	}
	if rec := e.doBody(http.MethodDelete, "/document/"+res.ID+"/", "alice", ""); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.doBody(http.MethodPost, "/document/", "alice", `{"parent":"`+wiki.RootSectionID+`","name":"seite"}`); rec.Code != http.StatusOK {
		t.Fatalf("Anna's page: %d %s", rec.Code, rec.Body.String())
	}
	again := e.register("bob", pageItem(id, "seite.md", doc))[0]
	if again.State != reservations.StateRejected || again.Reason != reservations.ReasonPageDeleted || again.ID != "" || again.Epoch != "" {
		t.Errorf("after the delete: %+v", again)
	}
}

// Nothing stays when the state cannot be saved; a page whose state was saved but whose
// registration was not stored (a crash) is answered done, its missing file written again
func TestOfflinePageStoreFailures(t *testing.T) {
	e := newSyncEnv(t)
	doc := newClientPage(t, automerge.NewActorID(), "# Neu\n")

	if os.Geteuid() != 0 {
		documents := filepath.Join(e.stateDir, "documents")
		if err := os.Chmod(documents, 0o500); err != nil {
			t.Fatal(err)
		}
		id := newReservationID(t)
		res := e.register("bob", pageItem(id, "neu.md", doc))[0]
		if err := os.Chmod(documents, 0o700); err != nil {
			t.Fatal(err)
		}
		if res.State != reservations.StateRejected || res.Reason != reservations.ReasonInternal {
			t.Errorf("failing save: %+v", res)
		}
		if e.ss.UUIDExists(id) || e.exists("neu.md") {
			t.Fatal("something stayed of the failed adoption")
		}
		if res = e.register("bob", pageItem(id, "neu.md", doc))[0]; res.State != reservations.StateDone || res.Path != "neu.md" {
			t.Errorf("registered again: %+v", res)
		}
	}

	// a crash after the state was saved, before the file and the registration
	id := newReservationID(t)
	cd, err := collab.ParseClientDocument(doc.Save())
	if err != nil {
		t.Fatal(err)
	}
	// the crash: the file is gone and the registry never heard of it
	e.tm.SetAfterDiskChange(func() {
		if err := os.Remove(filepath.Join(e.project, "docs", "absturz.md")); err != nil {
			t.Error(err)
		}
		panic("crash")
	})
	func() {
		unlock := e.ss.LockSync()
		e.tm.LockFS()
		defer func() {
			_ = recover()
			e.tm.UnlockFS()
			unlock()
		}()
		_, _ = e.ss.AdoptLocked(cd, id, "absturz.md", e.authn.UserByUsername("bob").ID, id)
	}()
	e.tm.SetAfterDiskChange(nil)
	_, epoch, ok := e.ss.StateByUUID(id)
	if !ok {
		t.Fatal("the state was not saved before the crash")
	}
	e.tm.CreateItemTree()
	res := e.register("bob", pageItem(id, "absturz.md", doc))[0]
	if res.State != reservations.StateDone || res.Path != "absturz.md" || res.Epoch != epoch || !slices.Equal(res.Heads, headsOf(doc)) ||
		res.ID != id || e.docID("absturz.md") != id {
		t.Errorf("after the crash: %+v", res)
	}
	if got := e.readFile("absturz.md"); got != "# Neu\n" {
		t.Errorf("file %q", got)
	}
	// a uuid adopted for another account
	other := newReservationID(t)
	unlock := e.ss.LockSync()
	e.tm.LockFS()
	cd, _ = collab.ParseClientDocument(newClientPage(t, automerge.NewActorID(), "y\n").Save())
	_, err = e.ss.AdoptLocked(cd, other, "anna.md", e.authn.UserByUsername("alice").ID, itemids.NewID())
	e.tm.UnlockFS()
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	e.tm.CreateItemTree()
	if r := e.register("bob", pageItem(other, "anna.md", doc))[0]; r.State != reservations.StateRejected || r.Reason != reservations.ReasonIDExists {
		t.Errorf("bob with Anna's uuid: %+v", r)
	}
}

// A repeated registration whose row is gone does not bring back a page that was deleted outside
// the server while it was not loaded: not when its folder is gone, and not when it changed after
// its adoption, because then the missing file was not lost in a crash
func TestOfflinePageRecoveryDeleted(t *testing.T) {
	e := newSyncEnv(t)
	bob := e.authn.UserByUsername("bob").ID
	adopt := func(id string, rel string, doc *automerge.Doc) {
		t.Helper()
		cd, err := collab.ParseClientDocument(doc.Save())
		if err != nil {
			t.Fatal(err)
		}
		unlock := e.ss.LockSync()
		e.tm.LockFS()
		_, err = e.ss.AdoptLocked(cd, id, rel, bob, itemids.NewID())
		e.tm.UnlockFS()
		unlock()
		if err != nil {
			t.Fatal(err)
		}
		e.tm.CreateItemTree()
	}

	// the folder is gone
	if err := os.Mkdir(filepath.Join(e.project, "docs", "weg"), 0o755); err != nil {
		t.Fatal(err)
	}
	doc := newClientPage(t, automerge.NewActorID(), "# Weg\n")
	id := newReservationID(t)
	adopt(id, "weg/seite.md", doc)
	if err := os.RemoveAll(filepath.Join(e.project, "docs", "weg")); err != nil {
		t.Fatal(err)
	}
	e.tm.CreateItemTree()
	if r := e.register("bob", pageItem(id, "weg/seite.md", doc))[0]; r.State != reservations.StateRejected || r.Reason != reservations.ReasonPageDeleted {
		t.Errorf("folder gone: %+v", r)
	}
	if e.exists("weg") || e.exists("weg/seite.md") {
		t.Error("the deleted page came back")
	}

	// the page changed after its adoption
	doc = newClientPage(t, automerge.NewActorID(), "# Geändert\n")
	id = newReservationID(t)
	adopt(id, "geaendert.md", doc)
	a := newTestClient(t, e, "alice")
	a.connect(e.docID("geaendert.md"))
	a.insertText(0, "x")
	a.settle()
	a.disconnect()
	eventually(t, "the document to be unloaded", func() bool { return e.ss.Stats().LoadedDocuments == 0 })
	if got := e.readFile("geaendert.md"); got != "x# Geändert\n" {
		t.Fatalf("file %q", got)
	}
	if err := os.Remove(filepath.Join(e.project, "docs", "geaendert.md")); err != nil {
		t.Fatal(err)
	}
	e.tm.CreateItemTree()
	if r := e.register("bob", pageItem(id, "geaendert.md", doc))[0]; r.State != reservations.StateRejected || r.Reason != reservations.ReasonPageDeleted {
		t.Errorf("changed page: %+v", r)
	}
	if e.exists("geaendert.md") {
		t.Error("the deleted page came back")
	}
}

// An open of the path during the adoption finds the adopted state: the same epoch and no change
// from disk
func TestOfflinePageConcurrentOpen(t *testing.T) {
	e := newSyncEnv(t)
	doc := newClientPage(t, automerge.NewActorID(), "# Gleichzeitig\n")
	done := make(chan *reservations.Result, 1)
	go func() {
		results, err := e.rs.reservations.Register(e.authn.UserByUsername("bob").ID,
			&reservations.RegisterRequest{Items: []reservations.Item{pageItem(newReservationID(t), "gleichzeitig.md", doc)}})
		if err != nil {
			t.Error(err)
		}
		done <- results[0]
	}()
	for e.tm.DocumentAt("gleichzeitig.md") == nil {
		select {
		case <-done:
			t.Fatal("the registration finished before the open")
		default:
		}
		e.tm.CreateItemTree()
	}
	id := e.docID("gleichzeitig.md")
	a := newTestClient(t, e, "alice")
	a.connect(id)
	res := <-done
	if res.State != reservations.StateDone || a.epoch != res.Epoch || !slices.Equal(headsOf(a.doc), res.Heads) {
		t.Errorf("alice sees epoch %s heads %v, the registration %+v", a.epoch, headsOf(a.doc), res)
	}
	a.settle()
	for _, user := range a.actors {
		if user == collab.ActorUserDisk {
			t.Error("a change from disk")
		}
	}
}

// loseStates restarts the server without its document states, as after a state directory that
// was restored only in part
func (e *syncEnv) loseStates() {
	e.t.Helper()
	e.stop()
	if err := os.RemoveAll(filepath.Join(e.stateDir, "documents")); err != nil {
		e.t.Fatal(err)
	}
	e.start()
}

// The state of a page is gone, but the page is there: a repeated registration is answered done
// with the page, and the epoch and heads of its adoption. The client has these heads and the
// server does not know the epoch, so the client rebases: nothing is lost or doubled.
func TestOfflinePageStateLost(t *testing.T) {
	for name, lose := range map[string]func(e *syncEnv, id string){
		"states deleted": func(e *syncEnv, _ string) { e.loseStates() },
		"states deleted, page opened since": func(e *syncEnv, id string) {
			e.loseStates()
			newTestClient(e.t, e, "alice").connect(id)
		},
		"state corrupt": func(e *syncEnv, id string) {
			e.stop()
			if err := os.WriteFile(filepath.Join(e.stateDir, "documents", id+".automerge"), []byte("no document"), 0o600); err != nil {
				e.t.Fatal(err)
			}
			e.start()
			newTestClient(e.t, e, "alice").connect(id)
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSyncEnv(t)
			b := newTestClient(t, e, "bob")
			const text = "# Neu\n"
			doc := newClientPage(t, b.actorID, text)
			id := newReservationID(t)
			res := e.register("bob", pageItem(id, "neu.md", doc))[0]
			if res.State != reservations.StateDone {
				t.Fatalf("register: %+v", res)
			}
			// the answer is lost; others and the client go on
			a := newTestClient(t, e, "alice")
			a.connect(res.ID)
			a.appendText("Alice\n")
			eventually(t, "alice's edit in the file", func() bool { return e.readFile("neu.md") == text+"Alice\n" })
			a.disconnect()
			if err := doc.Path(collab.ContentKey).Text().Insert(0, "Bob\n"); err != nil {
				t.Fatal(err)
			}
			if _, err := doc.Commit("offline"); err != nil {
				t.Fatal(err)
			}
			lose(e, id)

			again := e.register("bob", pageItem(id, "neu.md", doc))[0]
			if again.State != reservations.StateDone || again.Path != "neu.md" || again.ID != id || again.Epoch != res.Epoch ||
				!slices.Equal(again.Heads, res.Heads) {
				t.Fatalf("repeated: %+v, first %+v", again, res)
			}
			b.mu.Lock()
			b.doc, b.epoch = doc, again.Epoch
			b.mu.Unlock()
			b.rebase(again.ID, text)
			want := "Bob\n" + text + "Alice\n"
			eventually(t, "both edits once", func() bool { return e.readFile("neu.md") == want })
			b.settle()
			if got := b.text(); got != want {
				t.Errorf("text %q", got)
			}
		})
	}
}

// Without its state, a page is found by its id wherever it is; a deleted one stays page-deleted,
// also when another page is at its path, whose id is never given out
func TestOfflinePageStateLostMovedOrDeleted(t *testing.T) {
	move := func(e *syncEnv, id string) {
		e.postMove("alice", collab.MoveRequest{Type: wiki.TypeDocument, ID: id, Parent: e.docID("guide")})
	}
	remove := func(e *syncEnv, id string) {
		if rec := e.doBody(http.MethodDelete, "/document/"+id+"/", "alice", ""); rec.Code != http.StatusOK {
			e.t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
		}
	}
	create := func(e *syncEnv, _ string) {
		if rec := e.doBody(http.MethodPost, "/document/", "alice", `{"parent":"`+wiki.RootSectionID+`","name":"neu"}`); rec.Code != http.StatusOK {
			e.t.Fatalf("another page: %d %s", rec.Code, rec.Body.String())
		}
	}
	lose := func(e *syncEnv, _ string) { e.loseStates() }
	for name, c := range map[string]struct {
		steps []func(e *syncEnv, id string)
		// want is the path of the page, "" for page-deleted
		want string
	}{
		"moved, then lost":                        {[]func(*syncEnv, string){move, lose}, "guide/neu.md"},
		"lost, then moved":                        {[]func(*syncEnv, string){lose, move}, "guide/neu.md"},
		"moved, another page at the old path":     {[]func(*syncEnv, string){move, create, lose}, "guide/neu.md"},
		"deleted, then lost":                      {[]func(*syncEnv, string){remove, lose}, ""},
		"lost, then deleted":                      {[]func(*syncEnv, string){lose, remove}, ""},
		"deleted, another page at the old path":   {[]func(*syncEnv, string){remove, create, lose}, ""},
		"lost, deleted, another page at the path": {[]func(*syncEnv, string){lose, remove, create}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSyncEnv(t)
			id := newReservationID(t)
			item := pageItem(id, "neu.md", newClientPage(t, automerge.NewActorID(), "# Neu\n"))
			if res := e.register("bob", item)[0]; res.State != reservations.StateDone {
				t.Fatalf("register: %+v", res)
			}
			for _, step := range c.steps {
				step(e, id)
			}
			again := e.register("bob", item)[0]
			if c.want == "" {
				if again.State != reservations.StateRejected || again.Reason != reservations.ReasonPageDeleted || again.ID != "" ||
					again.Path != "" || again.Epoch != "" {
					t.Errorf("repeated: %+v", again)
				}
				return
			}
			if again.State != reservations.StateDone || again.Path != c.want || again.ID != id {
				t.Errorf("repeated: %+v", again)
			}
		})
	}
}

// Links to a renamed page are still corrected after its state was lost
func TestOfflinePageStateLostLinks(t *testing.T) {
	e := newSyncEnv(t)
	e.putOnDisk("guide/neu.md", "someone else's")
	id := newReservationID(t)
	page := newClientPage(t, automerge.NewActorID(), "# Neu\n")
	if res := e.register("bob", pageItem(id, "guide/neu.md", page))[0]; res.Path != "guide/neu-2.md" {
		t.Fatalf("register: %+v", res)
	}
	e.loseStates()
	b := newTestClient(t, e, "bob")
	b.connect(e.docID("index.md"))
	b.appendText("[Neu](guide/neu.md)\n")
	if res := e.register("bob", pageItem(id, "guide/neu.md", page, pageLink(e, b, "guide/neu.md")))[0]; res.State != reservations.StateDone {
		t.Fatalf("repeated: %+v", res)
	}
	b.waitFor("the rewrite", func() bool { return b.textLocked() == "# Home\n[Neu](guide/neu-2.md)\n" })
}
