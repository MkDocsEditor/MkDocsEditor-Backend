package collab

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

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

// syncMessage builds a sync message with no heads and needs, the haves and the change chunks
func syncMessage(haves [][]byte, changes ...[]byte) []byte {
	b := []byte{syncMessageType, 0, 0}
	b = uleb(b, len(haves))
	for _, bloom := range haves {
		b = append(b, 0) // no last sync hashes
		b = uleb(b, len(bloom))
		b = append(b, bloom...)
	}
	b = uleb(b, len(changes))
	for _, c := range changes {
		b = uleb(b, len(c))
		b = append(b, c...)
	}
	return b
}

// bloomFilter is the encoding of a bloom filter with the given parameters and bits
func bloomFilter(entries int, bitsPerEntry int, probes int, bits int) []byte {
	b := uleb(uleb(uleb(nil, entries), bitsPerEntry), probes)
	return append(b, make([]byte, bits)...)
}

// The bloom filter of a have is checked: Automerge 0.5 computes as many probes as it says for
// every change since the last sync
func TestScanSyncMessageBloom(t *testing.T) {
	for name, c := range map[string]struct {
		haves [][]byte
		ok    bool
	}{
		"no filter":       {[][]byte{{}}, true},
		"as Automerge":    {[][]byte{bloomFilter(20, 10, 7, 25)}, true},
		"no have":         {nil, true},
		"10 million":      {[][]byte{bloomFilter(1, 10, 10_000_000, 2)}, false},
		"11 probes":       {[][]byte{bloomFilter(1, 10, 11, 2)}, false},
		"11 bits":         {[][]byte{bloomFilter(1, 11, 7, 2)}, false},
		"too few bits":    {[][]byte{bloomFilter(20, 10, 7, 24)}, false},
		"too many bits":   {[][]byte{bloomFilter(20, 10, 7, 26)}, false},
		"two haves":       {[][]byte{{}, {}}, false},
		"huge entries":    {[][]byte{bloomFilter(1<<40, 10, 7, 0)}, false},
		"truncated count": {[][]byte{{0x80}}, false},
	} {
		_, err := scanSyncMessage(syncMessage(c.haves), syncMessageLimits())
		if (err == nil) != c.ok || errors.Is(err, errSyncMessageTooLarge) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The authors of the changes of a message count towards the actor limit, and a compressed change
// is scanned like any other (Automerge 0.5 sends changes uncompressed, but a client may not)
func TestScanSyncMessageAuthorsAndCompressed(t *testing.T) {
	doc := clientPage(t, "aa00", "x")
	var chunks [][]byte
	for i := range 4 {
		if err := doc.SetActorID(fmt.Sprintf("aa%02d", i+1)); err != nil {
			t.Fatal(err)
		}
		if err := doc.Path(ContentKey).Text().Insert(0, "y"); err != nil {
			t.Fatal(err)
		}
		hash, err := doc.Commit("edit")
		if err != nil {
			t.Fatal(err)
		}
		ch, err := doc.Change(hash)
		if err != nil {
			t.Fatal(err)
		}
		chunks = append(chunks, ch.Save())
	}
	lim := syncMessageLimits()
	lim.actors = 3
	if _, err := scanSyncMessage(syncMessage(nil, chunks[:3]...), lim); err != nil {
		t.Errorf("three authors: %v", err)
	}
	if _, err := scanSyncMessage(syncMessage(nil, chunks...), lim); !errors.Is(err, errSyncMessageTooLarge) {
		t.Errorf("four authors: %v", err)
	}

	big := clientPage(t, "bb01", "")
	if err := big.Path(ContentKey).Text().Insert(0, strings.Repeat("z", 5000)); err != nil {
		t.Fatal(err)
	}
	hash, err := big.Commit("big")
	if err != nil {
		t.Fatal(err)
	}
	ch, err := big.Change(hash)
	if err != nil {
		t.Fatal(err)
	}
	compressed := compressChange(t, ch.Save())
	counts, err := scanSyncMessage(syncMessage(nil, compressed), syncMessageLimits())
	if err != nil || counts.ops < 5000 || counts.inflated == 0 {
		t.Fatalf("compressed change: %+v %v", counts, err)
	}
}

// Changes that wait for missing dependencies are counted until nothing is missing; a document
// that is loaded drops them
func TestDepQueue(t *testing.T) {
	defer func(n int) { maxQueuedChanges = n }(maxQueuedChanges)
	maxQueuedChanges = 2
	server := clientPage(t, "aa01", "x")
	client, err := server.Fork()
	if err != nil {
		t.Fatal(err)
	}
	if err = client.SetActorID("bb01"); err != nil {
		t.Fatal(err)
	}
	var changes []*automerge.Change
	for i := range 3 {
		if err = client.Path(ContentKey).Text().Insert(0, fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
		hash, err := client.Commit("edit")
		if err != nil {
			t.Fatal(err)
		}
		ch, err := client.Change(hash)
		if err != nil {
			t.Fatal(err)
		}
		changes = append(changes, ch)
	}
	var q depQueue
	// the second and third change without the first: both wait
	for _, ch := range changes[1:] {
		if err = server.Apply(ch); err != nil {
			t.Fatal(err)
		}
		q.update(server, []*automerge.Change{ch}, 1, 100)
	}
	if q.changes != 2 || !q.full() {
		t.Errorf("waiting: %+v", q)
	}
	dropped, err := dropQueued(server)
	if err != nil {
		t.Fatal(err)
	}
	if missing, _ := dropped.MissingDeps(); len(missing) != 0 {
		t.Errorf("a loaded document keeps waiting changes: %v", missing)
	}
	// the first arrives: nothing waits any more
	if err = server.Apply(changes[0]); err != nil {
		t.Fatal(err)
	}
	q.update(server, changes[:1], 1, 100)
	if q != (depQueue{}) {
		t.Errorf("after the missing change: %+v", q)
	}
}

// Large messages of a user wait for their share of the rate; one that would wait too long is
// refused
func TestHeavyLimiters(t *testing.T) {
	defer func(burst int, wait time.Duration) { heavyOpsBurst, maxHeavyWait = burst, wait }(heavyOpsBurst, maxHeavyWait)
	heavyOpsBurst, maxHeavyWait = 100_000, 100*time.Millisecond
	var h heavyLimiters
	done := make(chan struct{})
	if !h.wait("bob", 100_000, done) {
		t.Fatal("the burst")
	}
	if !h.wait("alice", 100_000, done) {
		t.Error("another user has a burst of her own")
	}
	if h.wait("bob", 100_000, done) {
		t.Error("bob's second burst right away")
	}
	start := time.Now()
	if !h.wait("bob", 10_000, done) || time.Since(start) < 30*time.Millisecond {
		t.Errorf("a small message waits for its share: %v", time.Since(start))
	}
}
