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

// waitingDoc returns a server document and three changes of a client to it, in order
func waitingDoc(t *testing.T) (*automerge.Doc, []*automerge.Change) {
	t.Helper()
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
	return server, changes
}

// Changes that wait for missing dependencies are counted until nothing is missing
func TestDepQueue(t *testing.T) {
	server, changes := waitingDoc(t)
	var q depQueue
	// the second and third change without the first: both wait
	for _, ch := range changes[1:] {
		if err := server.Apply(ch); err != nil {
			t.Fatal(err)
		}
		q.add(waitingIn(server, []*automerge.Change{ch}), 1, 100)
	}
	if q.changes != 2 || !q.over(waitLimits{changes: 2, ops: 10, bytes: 1000}) || q.over(waitLimits{changes: 3, ops: 10, bytes: 1000}) {
		t.Errorf("waiting: %+v", q)
	}
	// the first arrives: nothing waits any more
	if err := server.Apply(changes[0]); err != nil {
		t.Fatal(err)
	}
	q.add(waitingIn(server, changes[:1]), 1, 100)
	if q != (depQueue{}) {
		t.Errorf("after the missing change: %+v", q)
	}
}

// A loaded document drops the changes that waited; one that cannot be copied keeps them, and
// stays loaded
func TestDropWaiting(t *testing.T) {
	server, changes := waitingDoc(t)
	if got := dropWaiting("x.md", server); got != server {
		t.Error("a document without waiting changes is copied")
	}
	if err := server.Apply(changes[2]); err != nil {
		t.Fatal(err)
	}
	loaded, err := automerge.Load(server.Save())
	if err != nil {
		t.Fatal(err)
	}
	if missing, _ := loaded.MissingDeps(); len(missing) == 0 {
		t.Fatal("the saved state lost the waiting change")
	}
	dropped := dropWaiting("x.md", loaded)
	if missing, _ := dropped.MissingDeps(); len(missing) != 0 {
		t.Errorf("waiting changes kept: %v", missing)
	}
	if text, _ := ContentText(dropped); text != "x" {
		t.Errorf("text %q", text)
	}

	defer func(f func(*automerge.Doc) (*automerge.Doc, error)) { forkAtHeads = f }(forkAtHeads)
	forkAtHeads = func(*automerge.Doc) (*automerge.Doc, error) { return nil, errors.New("no memory") }
	if got := dropWaiting("x.md", loaded); got != loaded {
		t.Error("a failed copy replaces the document")
	}
}

// The waiting changes are counted per connection and per document: too many of one connection
// close it, too many of the document are dropped, and every editor syncs again
func TestCountWaiting(t *testing.T) {
	defer func(c, d waitLimits) { connWaiting, docWaiting = c, d }(connWaiting, docWaiting)
	connWaiting = waitLimits{changes: 2, ops: 1000, bytes: 1 << 20}
	docWaiting = waitLimits{changes: 3, ops: 1000, bytes: 1 << 20}
	server, changes := waitingDoc(t)
	ds := &docSession{doc: server, meta: &DocumentMeta{Path: "x.md"}, conns: map[*wsConn]struct{}{}}
	conn := func() *wsConn {
		c := &wsConn{session: ds, syncState: automerge.NewSyncState(ds.doc), done: make(chan struct{}), outgoing: make(chan outgoingMessage, 10)}
		ds.conns[c] = struct{}{}
		return c
	}
	bob, alice := conn(), conn()
	apply := func(c *wsConn, ch *automerge.Change) bool {
		t.Helper()
		if err := ds.doc.Apply(ch); err != nil {
			t.Fatal(err)
		}
		return ds.countWaitingLocked(c, []*automerge.Change{ch}, 1, 10)
	}
	if apply(bob, changes[2]) {
		t.Error("one waiting change closes")
	}
	if !apply(bob, changes[1]) {
		t.Error("two waiting changes of bob do not close him")
	}
	if alice.waiting.changes != 0 || ds.waiting.changes != 2 {
		t.Errorf("counted: alice %+v, document %+v", alice.waiting, ds.waiting)
	}
	// a third waiting change, of another connection: the document drops them all
	other, err := ds.doc.Fork()
	if err != nil {
		t.Fatal(err)
	}
	if err = other.SetActorID("cc01"); err != nil {
		t.Fatal(err)
	}
	if err = other.Path(ContentKey).Text().Insert(0, "c"); err != nil {
		t.Fatal(err)
	}
	if _, err = other.Commit("one"); err != nil {
		t.Fatal(err)
	}
	if err = other.Path(ContentKey).Text().Insert(0, "c"); err != nil {
		t.Fatal(err)
	}
	hash, err := other.Commit("two")
	if err != nil {
		t.Fatal(err)
	}
	ch, err := other.Change(hash)
	if err != nil {
		t.Fatal(err)
	}
	before := ds.doc
	if apply(alice, ch) {
		t.Error("alice's single waiting change closes her")
	}
	if ds.doc == before || ds.waiting != (depQueue{}) {
		t.Errorf("not dropped: %+v", ds.waiting)
	}
	if missing, _ := ds.doc.MissingDeps(); len(missing) != 0 {
		t.Errorf("waiting changes kept: %v", missing)
	}
	for c := range ds.conns {
		if c.waiting != (depQueue{}) || len(c.outgoing) == 0 {
			t.Errorf("connection not reset: %+v, %d messages", c.waiting, len(c.outgoing))
		}
	}
	// the first change arrives: bob's changes apply when he sends them again
	for _, ch := range changes {
		if apply(bob, ch) {
			t.Error("changes that do not wait close")
		}
	}
	if text, _ := ContentText(ds.doc); text != "210x" {
		t.Errorf("text %q", text)
	}
	if bob.waiting != (depQueue{}) {
		t.Errorf("bob still counted: %+v", bob.waiting)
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
