package api

import (
	"encoding/base64"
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
