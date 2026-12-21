package api

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/collab"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
	automerge "github.com/automerge/automerge-go"
)

// compactionLimits compact a page from 150 operations on, at once when it unloads
func startCompaction(e *syncEnv, retention time.Duration, interval time.Duration) {
	e.ss.CompactionDelay = 0
	e.ss.MaintenancePeriod = time.Hour
	e.ss.StartHistory(collab.HistoryLimits{CompactOperations: 150, CompactInterval: interval, ArchiveRetention: retention})
}

// uuidOf returns the uuid of the last initial-content of a client
func (c *testClient) uuidOf() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, m := range slices.Backward(c.messages) {
		if m["type"] == collab.MsgInitialContent {
			return m["uuid"].(string)
		}
	}
	c.t.Fatal("no initial-content")
	return ""
}

// growHistory adds operations to a page without changing its text, and waits until the server
// has them
func (c *testClient) growHistory(rel string, edits int) {
	c.t.Helper()
	for range edits {
		c.insertText(0, "x")
		c.edit(func(text *automerge.Text) error { return text.Delete(0, 1) })
	}
	c.mu.Lock()
	want := collab.FormatRevision(c.doc.Heads())
	c.mu.Unlock()
	eventually(c.t, "the server has the history", func() bool {
		_, revision, err := c.env.ss.ReadContent(c.env.tm.GetDocument(c.env.docID(rel)))
		return err == nil && revision == want
	})
}

// waitForEpochChange waits until the state of the uuid has another epoch than old
func waitForEpochChange(t *testing.T, e *syncEnv, uuid string, old string) string {
	t.Helper()
	var epoch string
	eventually(t, "the compaction", func() bool {
		_, ep, ok := e.ss.StateByUUID(uuid)
		epoch = ep
		return ok && ep != old
	})
	return epoch
}

func readSidecar(t *testing.T, e *syncEnv, uuid string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(e.stateDir, "documents", uuid+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err = json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

var archivedFeature = connectOptions{hello: map[string]any{"features": []string{collab.FeatureArchivedEpoch}}}

// A client that edited offline against an epoch that a compaction replaced uploads its changes,
// and they merge precisely with what was edited in the new epoch meanwhile, with their author
func TestArchivedEpochChangesMergePrecisely(t *testing.T) {
	e := newSyncEnv(t)
	startCompaction(e, 24*time.Hour, time.Hour)
	e.writeFile("index.md", "first line\nsecond line\n")
	id := e.docID("index.md")

	alice := newTestClient(t, e, "alice")
	alice.connect(id)
	alice.growHistory("index.md", 200)
	bob := newTestClient(t, e, "bob")
	bob.connect(id)
	alice.waitFor("bob's presence", func() bool { return len(alice.presences) == 1 })
	uuid, oldEpoch := bob.uuidOf(), bob.epoch

	// bob goes offline and edits
	bob.mu.Lock()
	bob.serverHeads = bob.doc.Heads()
	bob.mu.Unlock()
	bob.disconnect()
	bob.insertText(0, "bob offline\n")

	alice.disconnect()
	newEpoch := waitForEpochChange(t, e, uuid, oldEpoch)
	sidecar := readSidecar(t, e, uuid)
	if prev, _ := sidecar["previousEpochs"].([]any); len(prev) != 1 || prev[0] != oldEpoch {
		t.Fatalf("previousEpochs %v, want [%s]", sidecar["previousEpochs"], oldEpoch)
	}
	if ops, _ := sidecar["operations"].(float64); ops <= 0 || ops >= 150 {
		t.Fatalf("operations of the new epoch: %v", sidecar["operations"])
	}

	// someone edits the new epoch
	carol := newTestClient(t, e, "alice")
	carol.connect(id)
	if carol.epoch != newEpoch || carol.text() != "first line\nsecond line\n" {
		t.Fatalf("new epoch %s with %q", carol.epoch, carol.text())
	}
	carol.appendText("new epoch\n")
	carol.settle()

	// a client without the feature gets the current epoch, the coarse path
	plain := newTestClient(t, e, "bob")
	plain.epoch = oldEpoch
	plain.connect(id)
	if plain.epoch != newEpoch || plain.baseHeads != nil {
		t.Fatalf("plain client: epoch %s, baseHeads %v", plain.epoch, plain.baseHeads)
	}
	plain.disconnect()

	// so does a reader, also with the feature
	reader := newTestClient(t, e, "carol")
	reader.epoch = oldEpoch
	reader.connect(id, archivedFeature)
	if reader.epoch != newEpoch || reader.baseHeads != nil {
		t.Fatalf("reader: epoch %s, baseHeads %v", reader.epoch, reader.baseHeads)
	}
	reader.disconnect()

	bob.connect(id, archivedFeature)
	if bob.epoch != newEpoch {
		t.Fatalf("bob is in epoch %s, want %s", bob.epoch, newEpoch)
	}
	bob.mu.Lock()
	oldHeads := headsOf(bob.oldDoc)
	base := bob.baseHeads
	bob.mu.Unlock()
	if !slices.Equal(sortedCopy(base), sortedCopy(oldHeads)) {
		t.Fatalf("baseHeads %v, want the heads bob sent %v", base, oldHeads)
	}
	want := "bob offline\nfirst line\nsecond line\nnew epoch\n"
	bob.waitFor("the merged text", func() bool { return bob.textLocked() == want })
	carol.waitFor("bob's changes", func() bool { return carol.textLocked() == want })
	eventually(t, "the file", func() bool { return e.readFile("index.md") == want })

	// the changes keep bob's actor
	bob.mu.Lock()
	changes, err := bob.doc.Changes()
	bob.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(changes, func(ch *automerge.Change) bool { return ch.ActorID() == bob.actorID }) {
		t.Error("no change of bob's actor in the new epoch")
	}

	// uploading again (the answer was lost) changes nothing
	bob.disconnect()
	again := newTestClient(t, e, "bob")
	again.actorID = bob.actorID
	again.epoch = oldEpoch
	bob.mu.Lock()
	again.doc, again.serverHeads = bob.oldDoc, bob.serverHeads
	bob.mu.Unlock()
	again.connect(id, archivedFeature)
	again.waitFor("the text", func() bool { return again.textLocked() == want })
	again.settle()
	if got := e.serverText("index.md"); got != want {
		t.Fatalf("after the second upload: %q", got)
	}

	// changes of another user's actor are not merged: the client takes the coarse path
	mallory := newTestClient(t, e, "alice")
	mallory.epoch = oldEpoch
	bob.mu.Lock()
	forged, err := bob.oldDoc.Fork()
	bob.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err = forged.SetActorID(bob.actorID); err != nil {
		t.Fatal(err)
	}
	if err = forged.Path(collab.ContentKey).Text().Append("forged\n"); err != nil {
		t.Fatal(err)
	}
	if _, err = forged.Commit("forged"); err != nil {
		t.Fatal(err)
	}
	mallory.doc = forged
	mallory.connect(id, archivedFeature)
	if mallory.epoch != newEpoch || mallory.baseHeads != nil {
		t.Fatalf("forged upload: epoch %s, baseHeads %v", mallory.epoch, mallory.baseHeads)
	}
	if got := e.serverText("index.md"); strings.Contains(got, "forged") {
		t.Fatalf("forged text merged: %q", got)
	}
}

func sortedCopy(s []string) []string {
	c := slices.Clone(s)
	slices.Sort(c)
	return c
}

// After the archive expired, the client gets the current epoch without baseHeads and re-applies
// its edits as a text diff: no text is lost
func TestExpiredArchiveFallsBackToTextDiff(t *testing.T) {
	e := newSyncEnv(t)
	startCompaction(e, time.Nanosecond, time.Hour)
	e.writeFile("index.md", "first line\nsecond line\n")
	id := e.docID("index.md")

	alice := newTestClient(t, e, "alice")
	alice.connect(id)
	alice.growHistory("index.md", 200)
	uuid, oldEpoch := alice.uuidOf(), alice.epoch
	alice.mu.Lock()
	alice.serverHeads = alice.doc.Heads()
	alice.mu.Unlock()
	alice.disconnect()
	alice.appendText("offline\n")

	newEpoch := waitForEpochChange(t, e, uuid, oldEpoch)
	// the maintenance skips an archive whose lock is busy, as right after the compaction
	eventually(t, "the expiry", func() bool {
		e.ss.RunHistoryMaintenance()
		entries, err := os.ReadDir(filepath.Join(e.stateDir, "documents", "archive"))
		return err == nil && len(entries) == 0
	})

	alice.connect(id, archivedFeature)
	alice.mu.Lock()
	epoch, base, old, serverHeads := alice.epoch, alice.baseHeads, alice.oldDoc, alice.serverHeads
	alice.mu.Unlock()
	if epoch != newEpoch || base != nil {
		t.Fatalf("epoch %s (want %s), baseHeads %v", epoch, newEpoch, base)
	}
	// the different-epoch path of the clients: the diff from the server heads to the local text
	baseText, err := collab.TextAt(old, serverHeads)
	if err != nil {
		t.Fatal(err)
	}
	local, err := collab.ContentText(old)
	if err != nil {
		t.Fatal(err)
	}
	alice.edit(func(text *automerge.Text) error {
		current, err := text.Get()
		if err != nil {
			return err
		}
		if current != baseText {
			t.Fatalf("the current epoch has %q, the client's base %q", current, baseText)
		}
		return collab.SpliceDiff(text, baseText, local)
	})
	want := "first line\nsecond line\noffline\n"
	eventually(t, "the file", func() bool { return e.readFile("index.md") == want })
}

// A page compacted twice: the changes against the oldest epoch go into the archive of the
// middle one and from there into the current epoch
func TestArchivedEpochChain(t *testing.T) {
	e := newSyncEnv(t)
	startCompaction(e, 24*time.Hour, time.Nanosecond)
	e.writeFile("index.md", "first line\nsecond line\n")
	id := e.docID("index.md")

	alice := newTestClient(t, e, "alice")
	alice.connect(id)
	bob := newTestClient(t, e, "bob")
	bob.connect(id)
	alice.growHistory("index.md", 200)
	bob.waitFor("the history", func() bool { return bob.textLocked() == "first line\nsecond line\n" })
	uuid, first := bob.uuidOf(), bob.epoch
	bob.mu.Lock()
	bob.serverHeads = bob.doc.Heads()
	bob.mu.Unlock()
	bob.disconnect()
	bob.insertText(0, "bob offline\n")
	alice.disconnect()
	second := waitForEpochChange(t, e, uuid, first)

	// the second epoch grows and is compacted too, with an edit in between
	alice2 := newTestClient(t, e, "alice")
	alice2.connect(id)
	alice2.appendText("second epoch\n")
	alice2.growHistory("index.md", 200)
	alice2.disconnect()
	third := waitForEpochChange(t, e, uuid, second)
	sidecar := readSidecar(t, e, uuid)
	if prev, _ := sidecar["previousEpochs"].([]any); len(prev) != 2 || prev[0] != first || prev[1] != second {
		t.Fatalf("previousEpochs %v", sidecar["previousEpochs"])
	}

	bob.connect(id, archivedFeature)
	if bob.epoch != third {
		t.Fatalf("bob is in epoch %s, want %s", bob.epoch, third)
	}
	want := "bob offline\nfirst line\nsecond line\nsecond epoch\n"
	bob.waitFor("the merged text", func() bool { return bob.textLocked() == want })
	eventually(t, "the file", func() bool { return e.readFile("index.md") == want })
	for _, epoch := range []string{first, second} {
		data, err := os.ReadFile(filepath.Join(e.stateDir, "documents", "archive", uuid+"."+epoch+".json"))
		if err != nil {
			t.Fatal(err)
		}
		var meta collab.ArchiveMeta
		if err = json.Unmarshal(data, &meta); err != nil {
			t.Fatal(err)
		}
		if !meta.Transferred {
			t.Errorf("archive of %s not transferred", epoch)
		}
	}
}

// offlineAgainstCompaction sets up bob with two offline changes (the second depends on the first)
// against an epoch that a compaction then replaced. It returns them and the new epoch.
func offlineAgainstCompaction(t *testing.T, e *syncEnv, id string) (*testClient, []*automerge.Change, string) {
	t.Helper()
	return offlineAgainstCompactionOf(t, e, "index.md", newTestClient(t, e, "bob"))
}

// offlineAgainstCompactionOf is offlineAgainstCompaction for a page and a client
func offlineAgainstCompactionOf(t *testing.T, e *syncEnv, rel string, bob *testClient) (*testClient, []*automerge.Change, string) {
	t.Helper()
	id := e.docID(rel)
	alice := newTestClient(t, e, "alice")
	alice.connect(id)
	alice.growHistory(rel, 200)
	bob.connect(id)
	bob.waitFor("the text", func() bool { return bob.textLocked() == "first line\nsecond line\n" })
	uuid, oldEpoch := bob.uuidOf(), bob.epoch
	bob.mu.Lock()
	bob.serverHeads = bob.doc.Heads()
	bob.mu.Unlock()
	bob.disconnect()
	bob.insertText(0, "one\n")
	bob.appendText("two\n")
	bob.mu.Lock()
	changes, err := bob.doc.Changes(bob.serverHeads...)
	bob.mu.Unlock()
	if err != nil || len(changes) != 2 {
		t.Fatalf("offline changes %d (%v)", len(changes), err)
	}
	alice.disconnect()
	return bob, changes, waitForEpochChange(t, e, uuid, oldEpoch)
}

// sendArchivedChanges answers archived-epoch with the given changes. Caller holds mu.
func (c *testClient) sendArchivedChanges(m map[string]any, changes ...*automerge.Change) {
	_ = c.ws.WriteJSON(map[string]any{"type": collab.MsgArchivedChanges, "documentId": m["documentId"], "epoch": m["epoch"],
		"heads": headsOf(c.doc), "changes": base64.StdEncoding.EncodeToString(automerge.SaveChanges(changes))})
}

// A change the archive lacks is asked for with missing, and the merge is still precise
func TestArchivedEpochMissingChanges(t *testing.T) {
	e := newSyncEnv(t)
	startCompaction(e, 24*time.Hour, time.Hour)
	e.writeFile("index.md", "first line\nsecond line\n")
	id := e.docID("index.md")
	bob, changes, newEpoch := offlineAgainstCompaction(t, e, id)

	var missing []any
	bob.onArchived = func(c *testClient, m map[string]any) {
		if got := asSlice(m["missing"]); len(got) > 0 {
			missing = got
			c.sendArchivedChanges(m, changes[0])
			return
		}
		c.sendArchivedChanges(m, changes[1])
	}
	bob.connect(id, archivedFeature)
	if bob.epoch != newEpoch || bob.baseHeads == nil {
		t.Fatalf("epoch %s (want %s), baseHeads %v", bob.epoch, newEpoch, bob.baseHeads)
	}
	if len(missing) != 1 || missing[0] != changes[0].Hash().String() {
		t.Fatalf("missing %v, want [%s]", missing, changes[0].Hash())
	}
	want := "one\nfirst line\nsecond line\ntwo\n"
	eventually(t, "the file", func() bool { return e.readFile("index.md") == want })
}

// A client that never sends what is missing gives up after 64 rounds and takes the coarse path;
// during the pause that follows, the account's next upload for the page is told to try later
func TestArchivedEpochGivesUpAfterRounds(t *testing.T) {
	e := newSyncEnv(t)
	startCompaction(e, 24*time.Hour, time.Hour)
	e.writeFile("index.md", "first line\nsecond line\n")
	id := e.docID("index.md")
	bob, changes, newEpoch := offlineAgainstCompaction(t, e, id)

	rounds := 0
	bob.onArchived = func(c *testClient, m map[string]any) {
		rounds++
		c.sendArchivedChanges(m, changes[1])
	}
	bob.connect(id, archivedFeature)
	if bob.epoch != newEpoch || bob.baseHeads != nil || rounds != 64 {
		t.Fatalf("epoch %s (want %s), baseHeads %v, %d rounds", bob.epoch, newEpoch, bob.baseHeads, rounds)
	}
	if got := e.serverText("index.md"); strings.Contains(got, "one") || strings.Contains(got, "two") {
		t.Fatalf("part of a given-up upload merged: %q", got)
	}

	again := newTestClient(t, e, "bob")
	again.epoch = bob.oldDocEpoch(t)
	bob.mu.Lock()
	again.doc, again.serverHeads = bob.oldDoc, bob.serverHeads
	bob.mu.Unlock()
	if err := again.dial(id, archivedFeature); err != nil {
		t.Fatal(err)
	}
	if code := again.waitClosed(); code != collab.CloseTryAgainLater {
		t.Fatalf("upload in the pause closed with %d", code)
	}
}

// A costly exchange pauses only its page: another page of the account still merges precisely
func TestArchivedEpochPauseIsPerPage(t *testing.T) {
	e := newSyncEnv(t)
	startCompaction(e, 24*time.Hour, time.Hour)
	for _, rel := range []string{"index.md", "guide/setup.md"} {
		e.writeFile(rel, "first line\nsecond line\n")
	}
	costly, changes, _ := offlineAgainstCompactionOf(t, e, "index.md", newTestClient(t, e, "bob"))
	precise, _, newEpoch := offlineAgainstCompactionOf(t, e, "guide/setup.md", newTestClient(t, e, "bob"))

	costly.onArchived = func(c *testClient, m map[string]any) { c.sendArchivedChanges(m, changes[1]) }
	costly.connect(e.docID("index.md"), archivedFeature)
	if costly.baseHeads != nil {
		t.Fatalf("the costly exchange did not give up: %v", costly.baseHeads)
	}

	precise.connect(e.docID("guide/setup.md"), archivedFeature)
	if precise.epoch != newEpoch || precise.baseHeads == nil {
		t.Fatalf("other page: epoch %s (want %s), baseHeads %v", precise.epoch, newEpoch, precise.baseHeads)
	}
	want := "one\nfirst line\nsecond line\ntwo\n"
	eventually(t, "the file", func() bool { return e.readFile("guide/setup.md") == want })
}

// oldDocEpoch returns the epoch the client had before the last switch
func (c *testClient) oldDocEpoch(t *testing.T) string {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, m := range c.messages {
		if m["type"] == collab.MsgArchivedEpoch {
			return m["epoch"].(string)
		}
	}
	t.Fatal("no archived-epoch")
	return ""
}

// A client that does not answer gives up after the timeout and takes the coarse path
func TestArchivedEpochGivesUpAfterTimeout(t *testing.T) {
	e := newSyncEnv(t)
	startCompaction(e, 24*time.Hour, time.Hour)
	e.ss.ArchiveUploadTimeout = 200 * time.Millisecond
	e.writeFile("index.md", "first line\nsecond line\n")
	id := e.docID("index.md")
	bob, _, newEpoch := offlineAgainstCompaction(t, e, id)

	bob.onArchived = func(*testClient, map[string]any) {}
	bob.connect(id, archivedFeature)
	if bob.epoch != newEpoch || bob.baseHeads != nil {
		t.Fatalf("epoch %s (want %s), baseHeads %v", bob.epoch, newEpoch, bob.baseHeads)
	}
}

// Heads the client names that are not in the archive after the merge give up to the coarse path
func TestArchivedEpochGivesUpOnMissingClientHeads(t *testing.T) {
	e := newSyncEnv(t)
	startCompaction(e, 24*time.Hour, time.Hour)
	e.writeFile("index.md", "first line\nsecond line\n")
	id := e.docID("index.md")
	bob, changes, newEpoch := offlineAgainstCompaction(t, e, id)

	bob.onArchived = func(c *testClient, m map[string]any) {
		// claims the second change without sending it or anything that depends on it
		_ = c.ws.WriteJSON(map[string]any{"type": collab.MsgArchivedChanges, "documentId": m["documentId"], "epoch": m["epoch"],
			"heads": []string{changes[1].Hash().String()}, "changes": ""})
	}
	bob.connect(id, archivedFeature)
	if bob.epoch != newEpoch || bob.baseHeads != nil {
		t.Fatalf("epoch %s (want %s), baseHeads %v", bob.epoch, newEpoch, bob.baseHeads)
	}
}

// A client returning to several compacted pages at once uploads to all of them: the limit is
// one exchange per page, not per account
func TestArchivedEpochsOfManyPagesAtOnce(t *testing.T) {
	e := newSyncEnv(t)
	startCompaction(e, 24*time.Hour, time.Hour)
	pages := []string{"index.md", "guide/setup.md"}
	clients := map[string]*testClient{}
	for _, rel := range pages {
		e.writeFile(rel, "first line\nsecond line\n")
		bob, _, _ := offlineAgainstCompactionOf(t, e, rel, newTestClient(t, e, "bob"))
		clients[rel] = bob
	}
	// the first answer waits, so the exchanges overlap
	release := make(chan struct{})
	slow := clients[pages[0]]
	slow.onArchived = func(c *testClient, m map[string]any) {
		go func() {
			<-release
			c.mu.Lock()
			defer c.mu.Unlock()
			c.answerArchivedEpoch(m)
		}()
	}
	if err := slow.dial(e.docID(pages[0]), archivedFeature); err != nil {
		t.Fatal(err)
	}
	slow.waitFor("archived-epoch", func() bool {
		return slices.ContainsFunc(slow.messages, func(m map[string]any) bool { return m["type"] == collab.MsgArchivedEpoch })
	})
	fast := clients[pages[1]]
	fast.connect(e.docID(pages[1]), archivedFeature)

	// a second exchange for the same page waits
	twin := newTestClient(t, e, "bob")
	twin.epoch = slow.epoch
	slow.mu.Lock()
	twin.doc = slow.doc
	slow.mu.Unlock()
	if err := twin.dial(e.docID(pages[0]), archivedFeature); err != nil {
		t.Fatal(err)
	}
	if code := twin.waitClosed(); code != collab.CloseTryAgainLater {
		t.Fatalf("second exchange for the same page closed with %d", code)
	}
	close(release)
	slow.waitFor("initial-content", func() bool { return slow.syncState != nil })
	for _, rel := range pages {
		c := clients[rel]
		c.mu.Lock()
		base, errs := c.baseHeads, slices.Clone(c.errors)
		c.mu.Unlock()
		if base == nil || slices.Contains(errs, "rate-limited") {
			t.Fatalf("%s: baseHeads %v, errors %v", rel, base, errs)
		}
		want := "one\nfirst line\nsecond line\ntwo\n"
		eventually(t, "the file "+rel, func() bool { return e.readFile(rel) == want })
	}
}

// A page compacted and then moved keeps its id: a client of the old epoch connects with that id,
// and its changes are transferred from the archive into the page at its new path
func TestArchivedEpochAfterMove(t *testing.T) {
	e := newSyncEnv(t)
	startCompaction(e, 24*time.Hour, time.Hour)
	e.writeFile("notes.md", "first line\nsecond line\n")
	e.tm.CreateItemTree()
	id := e.docID("notes.md")
	bob, _, newEpoch := offlineAgainstCompactionOf(t, e, "notes.md", newTestClient(t, e, "bob"))
	e.postMove("alice", collab.MoveRequest{Type: wiki.TypeDocument, ID: id, Parent: e.docID("guide"), Name: "notes"})
	if got := e.docID("guide/notes.md"); got != id {
		t.Fatalf("the moved page has the id %s, want %s", got, id)
	}

	bob.connect(id, archivedFeature)
	if bob.epoch != newEpoch {
		t.Fatalf("bob is in epoch %s, want %s", bob.epoch, newEpoch)
	}
	want := "one\nfirst line\nsecond line\ntwo\n"
	bob.waitFor("the merged text", func() bool { return bob.textLocked() == want })
	eventually(t, "the file at the new path", func() bool { return e.readFile("guide/notes.md") == want })
	if e.exists("notes.md") {
		t.Error("the old path came back")
	}
	archives, err := filepath.Glob(filepath.Join(e.stateDir, "documents", "archive", bob.uuidOf()+".*.json"))
	if err != nil || len(archives) != 1 {
		t.Fatalf("archives %v (%v)", archives, err)
	}
	data, err := os.ReadFile(archives[0])
	if err != nil {
		t.Fatal(err)
	}
	var meta collab.ArchiveMeta
	if err = json.Unmarshal(data, &meta); err != nil {
		t.Fatal(err)
	}
	if !meta.Transferred {
		t.Error("the archive was not transferred")
	}
}
