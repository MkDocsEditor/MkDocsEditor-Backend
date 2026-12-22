package api

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/collab"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/gitstore"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/reservations"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
	automerge "github.com/automerge/automerge-go"
)

// Tests of the rename records and the rewrite worker, docs/offline-resources.md section 8

// pageLink names the page index.md as the client c knows it in a registration
func pageLink(e *syncEnv, c *testClient, destination string) reservations.DocumentLink {
	return reservations.DocumentLink{ID: e.docID("index.md"), ActorID: c.actorID, Path: "index.md", Destination: destination}
}

// putOnDisk writes a file into the wiki outside the server
func (e *syncEnv) putOnDisk(rel string, content string) {
	e.t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(e.project, "docs", filepath.FromSlash(rel))), 0o755); err != nil {
		e.t.Fatal(err)
	}
	e.writeFile(rel, content)
	e.tm.CreateItemTree()
}

// A connected client of the page receives the rewrite of its link; the same account's link from
// another actor stays
func TestRenameRewritesLinksOfTheActor(t *testing.T) {
	e := newSyncEnv(t)
	e.putOnDisk("guide/beet.png", "someone else's beet")
	b := newTestClient(t, e, "bob")
	laptop := newTestClient(t, e, "bob")
	b.connect(e.docID("index.md"))
	laptop.connect(e.docID("index.md"))
	b.appendText("Mine: ![Beet](guide/beet.png)\n")
	b.waitFor("own edit", func() bool { return strings.Contains(b.textLocked(), "Mine") })
	laptop.waitFor("bob's edit", func() bool { return strings.Contains(laptop.textLocked(), "Mine") })
	laptop.appendText("Laptop: [same](guide/beet.png)\n")
	b.waitFor("the laptop's edit", func() bool { return strings.Contains(b.textLocked(), "Laptop") })

	data := []byte("bob's beet")
	id := newReservationID(t)
	res := e.register("bob", fileItem(id, "guide/beet.png", data, pageLink(e, b, "guide/beet.png")))[0]
	if res.Path != "guide/beet-2.png" || !res.Renamed {
		t.Fatalf("registration = %+v", res)
	}
	want := "# Home\nMine: ![Beet](guide/beet-2.png)\nLaptop: [same](guide/beet.png)\n"
	b.waitFor("the rewrite", func() bool { return b.textLocked() == want })
	laptop.waitFor("the rewrite", func() bool { return laptop.textLocked() == want })
	eventually(t, "the file", func() bool { return e.readFile("index.md") == want })

	e.upload("bob", id, data)
	b.settle()
	if got := b.text(); got != want {
		t.Errorf("after completion: %q", got)
	}
}

// A link that reaches the server after the registration is rewritten when it arrives. One to the
// old name that is typed or pasted after that stays: its author has seen the new name.
func TestRenameLinksArrivingLater(t *testing.T) {
	e := newSyncEnv(t)
	e.putOnDisk("guide/beet.png", "someone else's beet")
	b := newTestClient(t, e, "bob")
	b.connect(e.docID("index.md"))
	b.disconnect()

	id := newReservationID(t)
	if res := e.register("bob", fileItem(id, "guide/beet.png", []byte("bob's beet"), pageLink(e, b, "guide/beet.png")))[0]; res.Path != "guide/beet-2.png" {
		t.Fatalf("registration = %+v", res)
	}
	b.appendText("Offline: ![Beet](<guide/beet.png> \"title\"){ width=\"300\" }\n")
	b.connect(e.docID("index.md"))
	want := "# Home\nOffline: ![Beet](<guide/beet-2.png> \"title\"){ width=\"300\" }\n"
	b.waitFor("the rewrite", func() bool { return b.textLocked() == want })

	b.appendText("Again: ![Beet](guide/beet.png)\n")
	want += "Again: ![Beet](guide/beet.png)\n"
	eventually(t, "the file", func() bool { return e.readFile("index.md") == want })
	b.settle()
	if got := b.text(); got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
}

// With more than 100 changes since the last authorship, the worker waits for the authorship job
// and rewrites the link then
func TestRenameWaitsForTheAuthorship(t *testing.T) {
	e := newSyncEnv(t)
	e.putOnDisk("guide/beet.png", "someone else's beet")
	b := newTestClient(t, e, "bob")
	b.connect(e.docID("index.md"))
	b.disconnect()
	id := newReservationID(t)
	e.register("bob", fileItem(id, "guide/beet.png", []byte("bob's beet"), pageLink(e, b, "guide/beet.png")))

	for i := range 150 {
		b.appendText(fmt.Sprintf("%d ", i))
	}
	b.appendText("\n![Beet](guide/beet.png)\n")
	b.connect(e.docID("index.md"))
	b.waitFor("the rewrite", func() bool { return strings.HasSuffix(b.textLocked(), "\n![Beet](guide/beet-2.png)\n") })
}

// A rename at completion rewrites the links again, also those the registration rewrite wrote
// (their destination holds characters of the server)
func TestRenameAtCompletionAfterRegistrationRename(t *testing.T) {
	e := newSyncEnv(t)
	e.putOnDisk("guide/beet.png", "someone else's beet")
	b := newTestClient(t, e, "bob")
	b.connect(e.docID("index.md"))
	b.appendText("![Beet](guide/beet.png)\n")

	data := []byte("bob's beet")
	id := newReservationID(t)
	e.register("bob", fileItem(id, "guide/beet.png", data, pageLink(e, b, "guide/beet.png")))
	b.waitFor("the first rewrite", func() bool { return b.textLocked() == "# Home\n![Beet](guide/beet-2.png)\n" })

	e.putOnDisk("guide/beet-2.png", "from git pull")
	e.upload("bob", id, data)
	if r := e.reservation("bob", id); r == nil || r.Path != "guide/beet-3.png" {
		t.Fatalf("reservation = %+v", r)
	}
	b.waitFor("the second rewrite", func() bool { return b.textLocked() == "# Home\n![Beet](guide/beet-3.png)\n" })
}

// A file that appears at the reserved path before completion: the link gets the new name
func TestRenameAtCompletion(t *testing.T) {
	e := newSyncEnv(t)
	b := newTestClient(t, e, "bob")
	b.connect(e.docID("index.md"))
	b.disconnect()
	data := []byte("mine")
	id := newReservationID(t)
	if res := e.register("bob", fileItem(id, "guide/late.png", data, pageLink(e, b, "guide/late.png")))[0]; res.Renamed {
		t.Fatalf("registration = %+v", res)
	}
	b.appendText("![Late](guide/late.png)\n")
	b.connect(e.docID("index.md"))
	b.settle()

	e.putOnDisk("guide/late.png", "from git pull")
	e.upload("bob", id, data)
	b.waitFor("the rewrite", func() bool { return b.textLocked() == "# Home\n![Late](guide/late-2.png)\n" })
}

// The requested folder was moved before the registration: the file goes into the moved folder
// and the link follows. The late fix leaves the requested path alone in the page, also for
// another actor's link, while the rename record is active.
func TestRenameIntoMovedFolder(t *testing.T) {
	e := newSyncEnv(t)
	b := newTestClient(t, e, "bob")
	laptop := newTestClient(t, e, "bob")
	b.connect(e.docID("index.md"))
	b.disconnect()
	laptop.connect(e.docID("index.md"))
	laptop.disconnect()

	// Alice moves the folder with guide/image.png; Bob's new image.png was meant for guide/
	e.postMove("alice", collab.MoveRequest{Type: wiki.TypeSection, ID: e.docID("guide"), Parent: wiki.RootSectionID, Name: "Handbuch"})
	id := newReservationID(t)
	res := e.register("bob", fileItem(id, "guide/image.png", []byte("bob's image"), pageLink(e, b, "guide/image.png")))[0]
	if res.Path != "Handbuch/image-2.png" || !res.Renamed {
		t.Fatalf("registration = %+v", res)
	}

	b.appendText("Mine: ![Bild](guide/image.png)\n")
	b.connect(e.docID("index.md"))
	b.waitFor("the rewrite", func() bool { return b.textLocked() == "# Home\nMine: ![Bild](Handbuch/image-2.png)\n" })
	laptop.appendText("Laptop: ![Bild](guide/image.png)\n")
	laptop.connect(e.docID("index.md"))
	// both lines were appended concurrently: their order is up to the merge
	mine, other := "Mine: ![Bild](Handbuch/image-2.png)\n", "Laptop: ![Bild](guide/image.png)\n"
	both := func(text string) bool {
		return len(text) == len("# Home\n")+len(mine)+len(other) && strings.Contains(text, mine) && strings.Contains(text, other)
	}
	b.waitFor("the laptop's link", func() bool { return both(b.textLocked()) })
	eventually(t, "the file", func() bool { return both(e.readFile("index.md")) })
	b.settle()
	if got := b.text(); !both(got) {
		t.Errorf("text = %q", got)
	}
}

// A folder move after the registration takes the rename record along: the rewritten link and a
// link to the requested path that arrives later get the moved final path
func TestRenameRecordMovesWithTheFolder(t *testing.T) {
	e := newSyncEnv(t)
	e.putOnDisk("guide/pics/new.png", "someone else's")
	b := newTestClient(t, e, "bob")
	b.connect(e.docID("index.md"))
	b.appendText("![New](guide/pics/new.png)\n")
	eventually(t, "the link on the server", func() bool { return strings.Contains(e.serverText("index.md"), "New") })
	b.disconnect()
	b.appendText("Offline: ![New](guide/pics/new.png)\n")
	data := []byte("bob's")
	id := newReservationID(t)
	e.register("bob", fileItem(id, "guide/pics/new.png", data, pageLink(e, b, "guide/pics/new.png")))
	eventually(t, "the rewrite", func() bool { return e.readFile("index.md") == "# Home\n![New](guide/pics/new-2.png)\n" })

	e.postMove("alice", collab.MoveRequest{Type: wiki.TypeSection, ID: e.docID("guide"), Parent: wiki.RootSectionID, Name: "Handbuch"})
	b.connect(e.docID("index.md"))
	want := "# Home\n![New](Handbuch/pics/new-2.png)\nOffline: ![New](Handbuch/pics/new-2.png)\n"
	b.waitFor("the rewrites after the move", func() bool { return b.textLocked() == want })

	e.upload("bob", id, data)
	if e.readFile("Handbuch/pics/new-2.png") != string(data) {
		t.Error("the file is not at the moved final path")
	}
	b.settle()
	if got := b.text(); got != want {
		t.Errorf("after completion: %q", got)
	}
}

// The rename records survive a restart of the backend
func TestRenameRecordSurvivesRestart(t *testing.T) {
	e := newSyncEnv(t)
	e.putOnDisk("guide/beet.png", "someone else's beet")
	b := newTestClient(t, e, "bob")
	b.connect(e.docID("index.md"))
	b.disconnect()
	e.register("bob", fileItem(newReservationID(t), "guide/beet.png", []byte("bob's beet"), pageLink(e, b, "guide/beet.png")))

	e.restart()
	b.appendText("![Beet](guide/beet.png)\n")
	b.connect(e.docID("index.md"))
	b.waitFor("the rewrite", func() bool { return b.textLocked() == "# Home\n![Beet](guide/beet-2.png)\n" })
}

// A link that was in the file before the server first loaded the page is written by the
// server's import, not by the uploader: it stays, also at a rename at completion (a full scan)
func TestRenameLeavesImportedLinksAlone(t *testing.T) {
	e := newSyncEnv(t)
	e.putOnDisk("guide/beet.png", "Anna's beet")
	e.writeFile("index.md", "# Home\nAnna's: ![Beet](guide/beet.png)\n")
	e.tm.CreateItemTree()
	b := newTestClient(t, e, "bob")
	b.connect(e.docID("index.md"))
	b.appendText("Bob's: ![Beet](guide/beet.png)\n")
	data := []byte("bob's beet")
	id := newReservationID(t)
	e.register("bob", fileItem(id, "guide/beet.png", data, pageLink(e, b, "guide/beet.png")))
	want := "# Home\nAnna's: ![Beet](guide/beet.png)\nBob's: ![Beet](guide/beet-2.png)\n"
	b.waitFor("the rewrite", func() bool { return b.textLocked() == want })

	e.putOnDisk("guide/beet-2.png", "from git pull")
	e.upload("bob", id, data)
	want = "# Home\nAnna's: ![Beet](guide/beet.png)\nBob's: ![Beet](guide/beet-3.png)\n"
	b.waitFor("the rewrite at completion", func() bool { return b.textLocked() == want })
	b.settle()
	if got := b.text(); got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
}

// A link that reached the server before a restart, and was not rewritten yet, is rewritten after
// it: the worker looks at every page with active records at startup
func TestRenameAfterRestart(t *testing.T) {
	e := newSyncEnv(t)
	e.putOnDisk("guide/beet.png", "someone else's beet")
	// the worker does not get to the page before the restart
	e.ss.SetRenameDelay(time.Hour)
	b := newTestClient(t, e, "bob")
	b.connect(e.docID("index.md"))
	b.disconnect()
	data := []byte("bob's beet")
	id := newReservationID(t)
	e.register("bob", fileItem(id, "guide/beet.png", data, pageLink(e, b, "guide/beet.png")))
	b.appendText("![Beet](guide/beet.png)\n")
	b.connect(e.docID("index.md"))
	eventually(t, "the link in the file", func() bool { return e.readFile("index.md") == "# Home\n![Beet](guide/beet.png)\n" })
	e.upload("bob", id, data)
	b.disconnect()

	e.restart()
	eventually(t, "the rewrite after the restart", func() bool { return e.readFile("index.md") == "# Home\n![Beet](guide/beet-2.png)\n" })
}

// After the page moved, a new link of the same actor is read from the page's new path only: one
// that would mean the requested path from the old path stays
func TestRenameNewLinkAfterPageMove(t *testing.T) {
	e := newSyncEnv(t)
	e.putOnDisk("garten/bilder/x.png", "someone else's")
	e.writeFile("garten/beete.md", "# Beete\n")
	if err := os.MkdirAll(filepath.Join(e.project, "docs", "haus"), 0o755); err != nil {
		t.Fatal(err)
	}
	e.tm.CreateItemTree()
	b := newTestClient(t, e, "bob")
	b.connect(e.docID("garten/beete.md"))
	b.appendText("![X](bilder/x.png)\n")
	link := reservations.DocumentLink{ID: e.docID("garten/beete.md"), ActorID: b.actorID, Path: "garten/beete.md", Destination: "bilder/x.png"}
	e.register("bob", fileItem(newReservationID(t), "garten/bilder/x.png", []byte("bob's"), link))
	b.waitFor("the rewrite", func() bool { return b.textLocked() == "# Beete\n![X](bilder/x-2.png)\n" })

	// the move notes the heads of the page itself: the worker does not run before the new link
	e.ss.SetRenameDelay(time.Hour)
	newID := e.docID("garten/beete.md")
	// the connection stays through the move
	e.postMove("alice", collab.MoveRequest{Type: wiki.TypeDocument, ID: newID, Parent: e.docID("haus")})
	b.waitFor("the moved link", func() bool { return b.textLocked() == "# Beete\n![X](../garten/bilder/x-2.png)\n" })
	b.appendText("![Neu](bilder/x.png)\n")
	want := "# Beete\n![X](../garten/bilder/x-2.png)\n![Neu](bilder/x.png)\n"
	eventually(t, "the new link on the server", func() bool { return strings.HasSuffix(e.serverText("haus/beete.md"), "![Neu](bilder/x.png)\n") })
	_, uuid, ok := e.ss.DocumentByID(newID)
	if !ok {
		t.Fatal("the moved page is not found")
	}
	e.ss.SetRenameDelay(20 * time.Millisecond)
	e.ss.ScheduleRenames(uuid)
	eventually(t, "the file", func() bool { return e.readFile("haus/beete.md") == want })
	b.settle()
	if got := b.text(); got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
}

// rebase connects a client whose page got another epoch meanwhile and applies its edits since base
// as a text diff with a new actor, as clients do without the archived epoch
func (c *testClient) rebase(docID string, base string) {
	c.t.Helper()
	c.mu.Lock()
	oldEpoch := c.epoch
	c.mu.Unlock()
	c.connect(docID)
	c.mu.Lock()
	epoch, baseHeads, old := c.epoch, c.baseHeads, c.oldDoc
	c.actorID = automerge.NewActorID()
	err := c.doc.SetActorID(c.actorID)
	c.mu.Unlock()
	if err != nil {
		c.t.Fatal(err)
	}
	if epoch == oldEpoch || baseHeads != nil {
		c.t.Fatalf("no rebase: epoch %s, baseHeads %v", epoch, baseHeads)
	}
	local, err := collab.ContentText(old)
	if err != nil {
		c.t.Fatal(err)
	}
	c.edit(func(text *automerge.Text) error { return collab.SpliceDiff(text, base, local) })
}

// After an epoch rebase the client registers the items its page links to again, with its new
// actor in the page. The items are done by then: the links the new actor inserted still get the
// path the server gave the item, also when they reached the server before the registration, and
// the other account's item at the requested path stays without them.
func TestRenameAfterRebase(t *testing.T) {
	const base = "# Home\n"
	for _, kind := range []string{wiki.TypeResource, wiki.TypeDocument} {
		for _, textFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s textFirst=%v", kind, textFirst), func(t *testing.T) {
				e := newSyncEnv(t)
				startCompaction(e, time.Hour, time.Hour)
				e.writeFile("index.md", base)
				requested, final := "guide/photo.png", "guide/photo-2.png"
				if kind == wiki.TypeDocument {
					requested, final = "guide/neu.md", "guide/neu-2.md"
				}
				e.putOnDisk(requested, "someone else's")
				docID := e.docID("index.md")

				// bob goes offline, the page is compacted, and he links his new item
				b := newTestClient(t, e, "bob")
				b.connect(docID)
				b.growHistory("index.md", 200)
				uuid, oldEpoch := b.uuidOf(), b.epoch
				b.disconnect()
				b.appendText("Mine: [new](" + requested + ")\n")
				waitForEpochChange(t, e, uuid, oldEpoch)

				// the gate: registered before the page connects, with the actor of the old epoch
				id := newReservationID(t)
				data := []byte("bob's photo")
				item := func(link reservations.DocumentLink) reservations.Item {
					if kind == wiki.TypeDocument {
						return pageItem(id, requested, newClientPage(t, automerge.NewActorID(), "# Neu\n"), link)
					}
					return fileItem(id, requested, data, link)
				}
				if res := e.register("bob", item(pageLink(e, b, requested)))[0]; res.Path != final || !res.Renamed {
					t.Fatalf("registration = %+v", res)
				}
				if kind == wiki.TypeResource {
					e.upload("bob", id, data)
				}

				// the text he carries over builds on the marker, although he did not know the name
				e.waitForMarkers()

				repeat := func() {
					if res := e.register("bob", item(pageLink(e, b, requested)))[0]; res.State != reservations.StateDone || res.Path != final {
						t.Fatalf("repeated registration = %+v", res)
					}
				}
				oldActor := b.actorID
				if textFirst {
					b.rebase(docID, base)
					eventually(t, "the link on the server", func() bool { return strings.Contains(e.serverText("index.md"), requested) })
					b.settle()
					repeat()
				} else {
					e.ss.SetRenameDelay(time.Hour)
					b.rebase(docID, base)
					repeat()
					e.ss.SetRenameDelay(20 * time.Millisecond)
					e.ss.ScheduleRenames(uuid)
				}
				if b.actorID == oldActor {
					t.Fatal("the rebase kept the actor")
				}
				want := base + "Mine: [new](" + final + ")\n"
				t.Cleanup(func() {
					if t.Failed() {
						t.Logf("bob has %q", b.text())
					}
				})
				b.waitFor("the rewrite", func() bool { return b.textLocked() == want })
				eventually(t, "the file", func() bool { return e.readFile("index.md") == want })
			})
		}
	}
}

// Others edited a page created offline since: a repeated registration whose state holds their
// changes still adds the record of the new actor in the page that links to it
func TestRenameRepeatedPageWithForeignChanges(t *testing.T) {
	e := newSyncEnv(t)
	e.putOnDisk("guide/neu.md", "someone else's")
	b := newTestClient(t, e, "bob")
	b.connect(e.docID("index.md"))
	id := newReservationID(t)
	res := e.register("bob", pageItem(id, "guide/neu.md", newClientPage(t, automerge.NewActorID(), "# Neu\n")))[0]
	if res.Path != "guide/neu-2.md" {
		t.Fatalf("registration = %+v", res)
	}
	a := newTestClient(t, e, "alice")
	a.connect(res.ID)
	a.appendText("Alice\n")
	eventually(t, "alice's edit", func() bool { return strings.Contains(e.serverText("guide/neu-2.md"), "Alice") })

	b.appendText("[Neu](guide/neu.md)\n")
	a.mu.Lock()
	item := pageItem(id, "guide/neu.md", a.doc, pageLink(e, b, "guide/neu.md"))
	a.mu.Unlock()
	if res = e.register("bob", item)[0]; res.State != reservations.StateDone || res.Path != "guide/neu-2.md" {
		t.Fatalf("repeated registration = %+v", res)
	}
	b.waitFor("the rewrite", func() bool { return b.textLocked() == "# Home\n[Neu](guide/neu-2.md)\n" })
}

// A new item at a path the renamed file had earlier: a link the actor types to it is right and
// stays, for the actor that has a record and for one whose record comes later
func TestRenameLeavesLinksToNewItemAtEarlierPath(t *testing.T) {
	for _, newActor := range []bool{false, true} {
		t.Run(fmt.Sprintf("newActor=%v", newActor), func(t *testing.T) {
			e := newSyncEnv(t)
			e.putOnDisk("guide/photo.png", "someone else's")
			docID := e.docID("index.md")
			b := newTestClient(t, e, "bob")
			b.connect(docID)
			// he does not hear of the new name before he types, with either actor
			b.disconnect()
			second := newTestClient(t, e, "bob")
			second.connect(docID)
			second.disconnect()
			data := []byte("bob's photo")
			id := newReservationID(t)
			item := fileItem(id, "guide/photo.png", data, pageLink(e, b, "guide/photo.png"))
			if res := e.register("bob", item)[0]; res.Path != "guide/photo-2.png" {
				t.Fatalf("registration = %+v", res)
			}
			e.upload("bob", id, data)
			e.postMove("alice", collab.MoveRequest{Type: wiki.TypeSection, ID: e.docID("guide"), Parent: wiki.RootSectionID, Name: "Handbuch"})
			e.putOnDisk("guide/photo-2.png", "alice's photo")

			if newActor {
				b = second
			}
			// the second link shows that the worker ran
			b.appendText("Alice's: ![A](guide/photo-2.png)\nMine: ![B](guide/photo.png)\n")
			b.connect(docID)
			if newActor {
				eventually(t, "the links on the server", func() bool { return strings.Contains(e.serverText("index.md"), "Mine") })
				item.Documents[0].ActorID = b.actorID
				if res := e.register("bob", item)[0]; res.State != reservations.StateDone || res.Path != "Handbuch/photo-2.png" {
					t.Fatalf("repeated registration = %+v", res)
				}
			}
			want := "# Home\nAlice's: ![A](guide/photo-2.png)\nMine: ![B](Handbuch/photo-2.png)\n"
			b.waitFor("the rewrite", func() bool { return strings.Contains(b.textLocked(), "[B](Handbuch/photo-2.png)") })
			b.settle()
			if got := b.text(); got != want {
				t.Errorf("text = %q, want %q", got, want)
			}
		})
	}
}

// The page moved before the repeated registration, and the client still names it by the path it
// knew: its links are read from there
func TestRenameRepeatedAfterPageMove(t *testing.T) {
	e := newSyncEnv(t)
	e.putOnDisk("garten/bilder/x.png", "someone else's")
	e.putOnDisk("garten/beete.md", "# Beete\n")
	if err := os.MkdirAll(filepath.Join(e.project, "docs", "haus"), 0o755); err != nil {
		t.Fatal(err)
	}
	e.tm.CreateItemTree()
	docID := e.docID("garten/beete.md")
	a := newTestClient(t, e, "bob")
	a.connect(docID)
	a.disconnect()
	b := newTestClient(t, e, "bob")
	b.connect(docID)
	b.disconnect()
	data := []byte("bob's")
	id := newReservationID(t)
	link := reservations.DocumentLink{ID: docID, ActorID: a.actorID, Path: "garten/beete.md", Destination: "bilder/x.png"}
	e.register("bob", fileItem(id, "garten/bilder/x.png", data, link))
	e.upload("bob", id, data)
	e.postMove("alice", collab.MoveRequest{Type: wiki.TypeDocument, ID: docID, Parent: e.docID("haus")})

	b.appendText("![X](bilder/x.png)\n")
	b.connect(docID)
	link.ActorID = b.actorID
	if res := e.register("bob", fileItem(id, "garten/bilder/x.png", data, link))[0]; res.State != reservations.StateDone {
		t.Fatalf("repeated registration = %+v", res)
	}
	b.waitFor("the rewrite", func() bool { return b.textLocked() == "# Beete\n![X](../garten/bilder/x-2.png)\n" })
}

// renamedPage registers a page of bob that he created offline as "garten/beete.md", which someone
// else has by then, with his link in index.md: the server creates it as "garten/beete-2.md"
func renamedPage(e *syncEnv, b *testClient) {
	e.t.Helper()
	res := e.register("bob", pageItem(newReservationID(e.t), "garten/beete.md",
		newClientPage(e.t, automerge.NewActorID(), "# Meine Beete\n"), pageLink(e, b, "garten/beete.md")))[0]
	if res.State != reservations.StateDone || res.Path != "garten/beete-2.md" {
		e.t.Fatalf("registration = %+v", res)
	}
}

// Who has seen the new name of his page means the other page with a link to the old name
func TestRenameLeavesLinksTypedAfterTheCorrection(t *testing.T) {
	e := newSyncEnv(t)
	b := newTestClient(t, e, "bob")
	b.connect(e.docID("index.md"))
	b.disconnect()
	e.putOnDisk("garten/beete.md", "# Annas Beete\n")
	b.appendText("[Meine](garten/beete.md)\n")
	renamedPage(e, b)
	b.connect(e.docID("index.md"))
	want := "# Home\n[Meine](garten/beete-2.md)\n"
	b.waitFor("the correction", func() bool { return b.textLocked() == want })

	b.appendText("[Annas](garten/beete.md)\n")
	want += "[Annas](garten/beete.md)\n"
	eventually(t, "the new link in the file", func() bool { return strings.Contains(e.readFile("index.md"), "[Annas]") })
	b.settle()
	if got := b.text(); got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
}

// The same when the page had no link to correct: he deleted his link before he was online again
func TestRenameLeavesLinksTypedWithoutACorrection(t *testing.T) {
	e := newSyncEnv(t)
	b := newTestClient(t, e, "bob")
	b.connect(e.docID("index.md"))
	e.putOnDisk("garten/beete.md", "# Annas Beete\n")
	renamedPage(e, b)
	b.settle()

	b.appendText("[Annas](garten/beete.md)\n")
	want := "# Home\n[Annas](garten/beete.md)\n"
	eventually(t, "the new link in the file", func() bool { return strings.Contains(e.readFile("index.md"), "[Annas]") })
	b.settle()
	if got := b.text(); got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
}

// A link typed before the correction reached the client is corrected, however late it arrives
func TestRenameCorrectsLateLinks(t *testing.T) {
	e := newSyncEnv(t)
	b := newTestClient(t, e, "bob")
	b.connect(e.docID("index.md"))
	e.putOnDisk("garten/beete.md", "# Annas Beete\n")
	b.appendText("[Eins](garten/beete.md)\n")
	eventually(t, "the first link", func() bool { return strings.Contains(e.serverText("index.md"), "[Eins]") })
	b.disconnect()
	b.appendText("[Zwei](garten/beete.md)\n")
	renamedPage(e, b)
	eventually(t, "the first correction", func() bool { return e.readFile("index.md") == "# Home\n[Eins](garten/beete-2.md)\n" })
	b.connect(e.docID("index.md"))
	want := "# Home\n[Eins](garten/beete-2.md)\n[Zwei](garten/beete-2.md)\n"
	b.waitFor("the second correction", func() bool { return b.textLocked() == want })
}

// Taking the correction back by hand also means the other page: all characters left are from before
func TestRenameLeavesACorrectionTakenBack(t *testing.T) {
	e := newSyncEnv(t)
	b := newTestClient(t, e, "bob")
	b.connect(e.docID("index.md"))
	e.putOnDisk("garten/beete.md", "# Annas Beete\n")
	b.appendText("[Seite](garten/beete.md)\n")
	renamedPage(e, b)
	b.waitFor("the correction", func() bool { return b.textLocked() == "# Home\n[Seite](garten/beete-2.md)\n" })

	at := strings.Index(b.text(), "-2")
	b.edit(func(text *automerge.Text) error { return text.Delete(at, 2) })
	want := "# Home\n[Seite](garten/beete.md)\n"
	eventually(t, "the file", func() bool { return e.readFile("index.md") == want })
	b.settle()
	if got := b.text(); got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
}

// renameRecords returns the rename records of index.md as they are stored
func (e *syncEnv) renameRecords() []collab.RenameRecord {
	e.t.Helper()
	_, uuid, ok := e.ss.DocumentByID(e.docID("index.md"))
	if !ok {
		e.t.Fatal("index.md is not found")
	}
	return e.rs.reservations.RenameRecords(uuid)
}

// waitForMarkers waits until all paths of the rename records of index.md have a marker
func (e *syncEnv) waitForMarkers() {
	e.t.Helper()
	eventually(e.t, "the markers", func() bool {
		records := e.renameRecords()
		for _, r := range records {
			if len(r.Markers) == 0 || r.Pending != nil {
				return false
			}
		}
		return len(records) > 0
	})
}

// A second page created offline under the same name has its own record: its links go to it, those
// to the first stay
func TestRenameTwoPagesWithTheSameName(t *testing.T) {
	e := newSyncEnv(t)
	b := newTestClient(t, e, "bob")
	b.connect(e.docID("index.md"))
	e.putOnDisk("garten/beete.md", "# Annas Beete\n")
	b.appendText("[Eins](garten/beete.md)\n")
	renamedPage(e, b)
	b.waitFor("the first correction", func() bool { return b.textLocked() == "# Home\n[Eins](garten/beete-2.md)\n" })
	b.disconnect()
	b.appendText("[Zwei](garten/beete.md)\n")
	res := e.register("bob", pageItem(newReservationID(t), "garten/beete.md",
		newClientPage(t, automerge.NewActorID(), "# Noch mehr\n"), pageLink(e, b, "garten/beete.md")))[0]
	if res.Path != "garten/beete-3.md" {
		t.Fatalf("registration = %+v", res)
	}
	b.connect(e.docID("index.md"))
	want := "# Home\n[Eins](garten/beete-2.md)\n[Zwei](garten/beete-3.md)\n"
	b.waitFor("the second correction", func() bool { return b.textLocked() == want })
}

// A late link that was corrected and then set back stays, although it came after the marker
func TestRenameLeavesALateCorrectionTakenBack(t *testing.T) {
	e := newSyncEnv(t)
	b := newTestClient(t, e, "bob")
	b.connect(e.docID("index.md"))
	b.disconnect()
	e.putOnDisk("garten/beete.md", "# Annas Beete\n")
	b.appendText("[Seite](garten/beete.md)\n")
	renamedPage(e, b)
	e.waitForMarkers()
	b.connect(e.docID("index.md"))
	b.waitFor("the correction", func() bool { return b.textLocked() == "# Home\n[Seite](garten/beete-2.md)\n" })
	at := strings.Index(b.text(), "-2")
	b.edit(func(text *automerge.Text) error { return text.Delete(at, 2) })
	want := "# Home\n[Seite](garten/beete.md)\n"
	eventually(t, "the file", func() bool { return e.readFile("index.md") == want })
	b.settle()
	e.restart()
	time.Sleep(200 * time.Millisecond)
	if got := e.serverText("index.md"); got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
}

// Nobody sees the marker of a page without a link to correct: no file change, no feed entry, no
// commit, no push, no new time of the last change, no author, and wait_for_change goes on waiting
func TestRenameMarkerIsNoEdit(t *testing.T) {
	e := newGitEnv(t, gitstore.CommitterOptions{AfterLeave: 50 * time.Millisecond, AfterIdle: 50 * time.Millisecond})
	pushes := e.withPush()
	index := e.docID("index.md")
	e.subscribe("carol", pushes.device("carol"), http.StatusOK)
	e.pins(http.MethodPut, "/pins/family/"+index+"/", "alice", http.StatusOK)
	b := newTestClient(t, e, "bob")
	a := newTestClient(t, e, "alice")
	b.connect(index)
	a.connect(index)
	e.putOnDisk("garten/beete.md", "# Annas Beete\n")
	b.appendText("Hallo\n")
	eventually(t, "the push of the edit", func() bool { return pushes.count("carol") == 1 })

	// the page is registered, but the worker waits: what the registration does is over by then
	e.ss.SetRenameDelay(time.Hour)
	renamedPage(e, b)
	d := e.tm.GetDocument(index)
	_, uuid, _ := e.ss.DocumentByID(index)
	state := func() string {
		info, err := os.Stat(d.Path)
		if err != nil {
			t.Fatal(err)
		}
		authorship, err := e.ss.Authorship(d)
		if err != nil {
			t.Fatal(err)
		}
		entries := e.feed("alice", "").Entries
		return fmt.Sprintf("file %v, last change %v, commits %q, history %d, feed %d %s, pushes %d, authors %+v", info.ModTime(),
			e.sidecars()["index.md"].LastChange, e.commits(), len(e.history(index)), len(entries), entries[0].ID, pushes.count("carol"), authorship.Runs)
	}
	before := state()
	eventually(t, "the server to be quiet", func() bool {
		time.Sleep(400 * time.Millisecond)
		last := before
		before = state()
		return before == last
	})
	_, revision, err := e.ss.ReadContent(d)
	if err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	messages := len(a.messages)
	a.mu.Unlock()
	type wait struct {
		changed bool
		err     error
	}
	waited := make(chan wait, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()
		_, changed, err := e.ss.WaitForChange(ctx, d, revision)
		waited <- wait{changed, err}
	}()

	e.ss.SetRenameDelay(20 * time.Millisecond)
	e.ss.ScheduleRenames(uuid)
	e.waitForMarkers()
	if w := <-waited; w.err != nil || w.changed {
		t.Errorf("wait for change = %+v", w)
	}
	if _, now, err := e.ss.ReadContent(d); err != nil || now == revision {
		t.Fatalf("there is no marker: %v", err)
	}
	if after := state(); after != before {
		t.Errorf("after the marker:\n%s\nbefore:\n%s", after, before)
	}
	a.mu.Lock()
	for _, m := range a.messages[messages:] {
		if m["type"] != collab.MsgSyncRequest {
			t.Errorf("the clients hear of the marker: %v", m)
		}
	}
	a.mu.Unlock()

	// a real change after it is one
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, changed, err := e.ss.WaitForChange(ctx, d, revision)
		waited <- wait{changed, err}
	}()
	b.appendText("Noch was\n")
	if w := <-waited; w.err != nil || !w.changed {
		t.Errorf("wait for change after an edit = %+v", w)
	}
}

// A client takes a new actor for its stored copy, which has the new name already, and registers it
// although it need not: a link it types means the other page
func TestRenameSecondActorKnowsTheName(t *testing.T) {
	e := newSyncEnv(t)
	b := newTestClient(t, e, "bob")
	b.connect(e.docID("index.md"))
	e.putOnDisk("garten/beete.md", "# Annas Beete\n")
	b.appendText("[Meine](garten/beete.md)\n")
	id, page := newReservationID(t), newClientPage(t, automerge.NewActorID(), "# Meine Beete\n")
	e.register("bob", pageItem(id, "garten/beete.md", page, pageLink(e, b, "garten/beete.md")))
	want := "# Home\n[Meine](garten/beete-2.md)\n"
	b.waitFor("the correction", func() bool { return b.textLocked() == want })
	b.disconnect()

	b.mu.Lock()
	b.actorID = automerge.NewActorID()
	err := b.doc.SetActorID(b.actorID)
	b.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	b.appendText("[Annas](garten/beete.md)\n")
	want += "[Annas](garten/beete.md)\n"
	if res := e.register("bob", pageItem(id, "garten/beete.md", page, pageLink(e, b, "garten/beete.md")))[0]; res.State != reservations.StateDone {
		t.Fatalf("repeated registration = %+v", res)
	}
	b.connect(e.docID("index.md"))
	eventually(t, "the file", func() bool { return e.readFile("index.md") == want })
	b.settle()
	if got := b.text(); got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
}
