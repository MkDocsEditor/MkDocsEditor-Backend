package collab

import (
	"errors"
	"strings"
	"testing"

	"github.com/automerge/automerge-go"
)

// syncMessages runs the sync loop from a document to an empty one and returns the messages the
// document sends
func syncMessages(t *testing.T, from *automerge.Doc) [][]byte {
	t.Helper()
	to := automerge.New()
	a, b := automerge.NewSyncState(from), automerge.NewSyncState(to)
	var sent [][]byte
	for range 10 {
		progress := false
		for {
			msg, ok := a.GenerateMessage()
			if !ok {
				break
			}
			progress = true
			sent = append(sent, msg.Bytes())
			if _, err := b.ReceiveMessage(msg.Bytes()); err != nil {
				t.Fatal(err)
			}
		}
		for {
			msg, ok := b.GenerateMessage()
			if !ok {
				break
			}
			progress = true
			if _, err := a.ReceiveMessage(msg.Bytes()); err != nil {
				t.Fatal(err)
			}
		}
		if !progress {
			break
		}
	}
	return sent
}

// The scan reads the sync messages of Automerge: as many changes as automerge decodes, the
// operations of their columns
func TestScanSyncMessage(t *testing.T) {
	doc := clientPage(t, "aa01", "# Seite\n")
	for i := range 20 {
		if err := doc.Path(ContentKey).Text().Insert(0, strings.Repeat("x", i+1)); err != nil {
			t.Fatal(err)
		}
		if _, err := doc.Commit("edit"); err != nil {
			t.Fatal(err)
		}
	}
	withChanges := 0
	for _, raw := range syncMessages(t, doc) {
		counts, err := scanSyncMessage(raw, syncMessageLimits())
		if err != nil {
			t.Fatalf("scan: %v", err)
		}
		msg, err := automerge.LoadSyncMessage(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := counts.changes, int64(len(msg.Changes())); got != want {
			t.Errorf("%d changes scanned, automerge decodes %d", got, want)
		}
		if len(msg.Changes()) > 0 {
			withChanges++
			// the 8 characters of the page, 210 inserted ones and the objects of clientPage
			if counts.ops < 218 || counts.ops > 230 {
				t.Errorf("%d operations", counts.ops)
			}
		}
	}
	if withChanges == 0 {
		t.Fatal("no message carried changes")
	}

	// malformed messages
	for name, raw := range map[string][]byte{
		"empty":          {},
		"another type":   {0x41, 0, 0, 0, 0},
		"truncated":      {syncMessageType, 5},
		"a document":     append(uleb([]byte{syncMessageType, 0, 0, 0, 1}, len(docChunk(0, 0, nil))), docChunk(0, 0, nil)...),
		"no change data": {syncMessageType, 0, 0, 0, 1, 3, 1, 2, 3},
	} {
		if _, err := scanSyncMessage(raw, syncMessageLimits()); err == nil || errors.Is(err, errSyncMessageTooLarge) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A change of a few kilobytes with hundreds of thousands of operations is too large
func TestScanSyncMessageBomb(t *testing.T) {
	doc := clientPage(t, "aa01", "")
	if err := doc.Path(ContentKey).Text().Insert(0, strings.Repeat("a", 150_000)); err != nil {
		t.Fatal(err)
	}
	if err := doc.Path(ContentKey).Text().Delete(0, 150_000); err != nil {
		t.Fatal(err)
	}
	if _, err := doc.Commit("bomb"); err != nil {
		t.Fatal(err)
	}
	lim := syncMessageLimits()
	lim.ops = 50_000
	rejected := false
	for _, raw := range syncMessages(t, doc) {
		if _, err := scanSyncMessage(raw, lim); err != nil {
			if !errors.Is(err, errSyncMessageTooLarge) {
				t.Fatalf("not a limit: %v", err)
			}
			rejected = true
		}
	}
	if !rejected {
		t.Error("the bomb passed")
	}
	// too many changes
	two := clientPage(t, "aa02", "eins")
	if err := two.Path(ContentKey).Text().Insert(0, "zwei "); err != nil {
		t.Fatal(err)
	}
	if _, err := two.Commit("zwei"); err != nil {
		t.Fatal(err)
	}
	lim = syncMessageLimits()
	lim.changes = 1
	rejected = false
	for _, raw := range syncMessages(t, two) {
		if _, err := scanSyncMessage(raw, lim); err != nil {
			if !errors.Is(err, errSyncMessageTooLarge) {
				t.Fatalf("not a limit: %v", err)
			}
			rejected = true
		}
	}
	if !rejected {
		t.Error("two changes passed a limit of one")
	}
}
