package api

import (
	"encoding/base64"
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/collab"
	"github.com/automerge/automerge-go"
)

// A sync message whose changes hold more than a million operations is refused before it is
// decoded: a few kilobytes on the wire, minutes and gigabytes to apply. The connection closes
// with 1009 and the error too-large, the document stays as it was, and others keep editing.
func TestSyncMessageTooLarge(t *testing.T) {
	e := newSyncEnv(t)
	id := e.docID("guide/setup.md")
	before := e.serverText("guide/setup.md")
	alice := newTestClient(t, e, "alice")
	alice.connect(id)
	bob := newTestClient(t, e, "bob")
	bob.connect(id)

	bob.edit(func(text *automerge.Text) error {
		if err := text.Insert(0, strings.Repeat("a", 600_000)); err != nil {
			return err
		}
		return text.Delete(0, 600_000)
	})
	if code := bob.waitClosed(); code != collab.CloseMessageTooBig {
		t.Errorf("close code %d", code)
	}
	bob.mu.Lock()
	errs := slices.Clone(bob.errors)
	bob.mu.Unlock()
	if !slices.Contains(errs, collab.ErrCodeTooLarge) {
		t.Errorf("errors %v", errs)
	}
	if got := e.serverText("guide/setup.md"); got != before {
		t.Errorf("the document changed: %q", got)
	}
	alice.appendText("still editing\n")
	eventually(t, "alice's edit", func() bool { return strings.HasSuffix(e.serverText("guide/setup.md"), "still editing\n") })
}

// bloomAttack is a sync message of 15 bytes whose bloom filter (1 entry, 10 bits, its 2 bytes)
// asks for 10 million probes per change since the last sync: Automerge 0.5 would compute them all
func bloomAttack() []byte {
	return []byte{0x42, 0, 0, 1, 0, 8, 1, 10, 0x80, 0xad, 0xe2, 0x04, 0, 0, 0}
}

// sendRaw sends a sync message as it is
func (c *testClient) sendRaw(raw []byte) {
	c.send(map[string]any{"type": collab.MsgSyncRequest, "documentId": "", "syncMessage": base64.StdEncoding.EncodeToString(raw)})
}

// A bloom filter with millions of probes is a malformed message, for an editor and a reader
func TestSyncBloomFilterChecked(t *testing.T) {
	e := newSyncEnv(t)
	id := e.docID("guide/setup.md")
	for _, user := range []string{"bob", "carol"} {
		c := newTestClient(t, e, user)
		c.connect(id)
		start := time.Now()
		c.sendRaw(bloomAttack())
		if code := c.waitClosed(); code != collab.CloseProtocolError {
			t.Errorf("%s: close code %d", user, code)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("%s: took %v", user, d)
		}
	}
}

// A large message waits for a load slot before it is applied, also a reader's
func TestSyncHeavyMessageWaitsForSlot(t *testing.T) {
	e := newSyncEnv(t)
	id := e.docID("guide/setup.md")
	bob := newTestClient(t, e, "bob")
	bob.connect(id)
	carol := newTestClient(t, e, "carol")
	carol.connect(id)

	release := collab.HoldLoadSlots()
	big := strings.Repeat("b", 20_000)
	bob.appendText(big)
	carol.appendText("carol's " + big)
	time.Sleep(300 * time.Millisecond)
	if strings.HasSuffix(e.serverText("guide/setup.md"), big) {
		t.Error("bob's large message was applied without a slot")
	}
	carol.mu.Lock()
	early := slices.Contains(carol.errors, collab.ErrCodeReadOnly)
	carol.mu.Unlock()
	if early {
		t.Error("carol's large message was handled without a slot")
	}
	release()
	eventually(t, "bob's edit", func() bool { return strings.HasSuffix(e.serverText("guide/setup.md"), big) })
	carol.waitFor("read-only", func() bool { return slices.Contains(carol.errors, collab.ErrCodeReadOnly) })
	if strings.Contains(e.serverText("guide/setup.md"), "carol's") {
		t.Error("the reader's change reached the document")
	}
}

// waitingChanges returns a sync message with n changes of a new actor of c that all depend on a
// change the server never gets: they wait for it
func waitingChanges(t *testing.T, c *testClient, actor string, n int) []byte {
	t.Helper()
	c.mu.Lock()
	doc, err := c.doc.Fork()
	c.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err = doc.SetActorID(actor); err != nil {
		t.Fatal(err)
	}
	commit := func() automerge.ChangeHash {
		if err := doc.Path(collab.ContentKey).Text().Insert(0, "w"); err != nil {
			t.Fatal(err)
		}
		hash, err := doc.Commit("wait")
		if err != nil {
			t.Fatal(err)
		}
		return hash
	}
	missing := commit()
	for range n {
		commit()
	}
	changes, err := doc.Changes(missing)
	if err != nil {
		t.Fatal(err)
	}
	msg := []byte{0x42, 0, 0, 0}
	msg = binary.AppendUvarint(msg, uint64(len(changes)))
	for _, ch := range changes {
		raw := ch.Save()
		msg = binary.AppendUvarint(msg, uint64(len(raw)))
		msg = append(msg, raw...)
	}
	return msg
}

// Changes that wait for a change they depend on count for the connection that sent them: too
// many close only that connection. When the waiting changes of all connections are too many, the
// document drops them. Others keep editing either way.
func TestSyncWaitingChanges(t *testing.T) {
	e := newSyncEnv(t)
	id := e.docID("guide/setup.md")
	alice := newTestClient(t, e, "alice")
	alice.connect(id)
	expect := setupText
	edit := func(c *testClient, s string) {
		t.Helper()
		c.appendText(s)
		expect += s
		eventually(t, s, func() bool { return e.serverText("guide/setup.md") == expect })
	}
	refused := func(c *testClient) {
		t.Helper()
		if code := c.waitClosed(); code != collab.CloseMessageTooBig {
			t.Errorf("%s: close code %d", c.user, code)
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if !slices.Contains(c.errors, collab.ErrCodeTooLarge) {
			t.Errorf("%s: errors %v", c.user, c.errors)
		}
	}

	// above the limit of a connection, below that of the document
	bob := newTestClient(t, e, "bob")
	bob.connect(id)
	bob.sendRaw(waitingChanges(t, bob, "b0b0000000000000000000000000000a", 1_000))
	refused(bob)
	edit(alice, "alice 1\n")
	carol := newTestClient(t, e, "carol")
	carol.connect(id)
	carol.sendRaw(waitingChanges(t, carol, "ca401000000000000000000000000000", 1_000))
	refused(carol)

	// above the limit of the document: dropped, alice's sync starts again
	bob = newTestClient(t, e, "bob")
	bob.connect(id)
	bob.sendRaw(waitingChanges(t, bob, "b0b0000000000000000000000000000b", 9_500))
	refused(bob)
	edit(alice, "alice 2\n")
	bob = newTestClient(t, e, "bob")
	bob.connect(id)
	edit(bob, "bob\n")
	alice.waitFor("bob's edit", func() bool { return alice.textLocked() == expect })
}

// Changes saved while they waited are dropped when the document is loaded; the document keeps
// its epoch
func TestSyncWaitingChangesDroppedOnLoad(t *testing.T) {
	e := newSyncEnv(t)
	id := e.docID("guide/setup.md")
	alice := newTestClient(t, e, "alice")
	alice.connect(id)
	epoch := alice.epoch
	alice.disconnect()
	e.stop()

	files, _ := filepath.Glob(filepath.Join(e.stateDir, "documents", "*.automerge"))
	if len(files) != 1 {
		t.Fatalf("state files: %v", files)
	}
	saved, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	doc, err := automerge.Load(saved)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := automerge.LoadSyncMessage(waitingChanges(t, alice, "a11ce000000000000000000000000000", 3))
	if err != nil {
		t.Fatal(err)
	}
	if err = doc.Apply(msg.Changes()...); err != nil {
		t.Fatal(err)
	}
	if missing, _ := doc.MissingDeps(); len(missing) == 0 {
		t.Fatal("nothing waits")
	}
	if err = os.WriteFile(files[0], doc.Save(), 0o644); err != nil {
		t.Fatal(err)
	}

	e.start()
	bob := newTestClient(t, e, "bob")
	bob.connect(id)
	if bob.epoch != epoch || bob.text() != setupText {
		t.Errorf("epoch %s (was %s), text %q", bob.epoch, epoch, bob.text())
	}
	bob.mu.Lock()
	loaded, err := automerge.Load(bob.doc.Save())
	bob.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if missing, _ := loaded.MissingDeps(); len(missing) != 0 {
		t.Errorf("the loaded document still waits for %v", missing)
	}
}
