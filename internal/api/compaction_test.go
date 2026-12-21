package api

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/collab"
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

	// changes of another user's actor are refused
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
	if err = mallory.dial(id, archivedFeature); err != nil {
		t.Fatal(err)
	}
	if code := mallory.waitClosed(); code != collab.CloseForbidden {
		t.Fatalf("forged upload closed with %d", code)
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
