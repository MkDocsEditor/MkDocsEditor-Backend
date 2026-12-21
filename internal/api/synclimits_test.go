package api

import (
	"slices"
	"strings"
	"testing"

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
