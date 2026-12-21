package collab

import (
	"bytes"
	"compress/flate"
	"errors"
	"fmt"
	"strings"
	"testing"

	automerge "github.com/automerge/automerge-go"
)

// clientPage is a page as a client creates it offline: its own actor creates content
func clientPage(t *testing.T, actor string, text string) *automerge.Doc {
	t.Helper()
	doc := automerge.New()
	if err := doc.SetActorID(actor); err != nil {
		t.Fatal(err)
	}
	if err := doc.Path(ContentKey).Set(automerge.NewText(text)); err != nil {
		t.Fatal(err)
	}
	if _, err := doc.Commit("create"); err != nil {
		t.Fatal(err)
	}
	return doc
}

func TestParseClientDocument(t *testing.T) {
	doc := clientPage(t, "aa01", "---\ntitle: Beete\n---\n\n")
	if err := doc.Path(ContentKey).Text().Append("# Beete\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := doc.Commit("edit"); err != nil {
		t.Fatal(err)
	}
	cd, err := ParseClientDocument(doc.Save())
	if err != nil {
		t.Fatal(err)
	}
	if cd.Text != "---\ntitle: Beete\n---\n\n# Beete\n" || strings.Join(cd.Heads, ",") != strings.Join(formatHeads(doc.Heads()), ",") ||
		strings.Join(cd.Actors, ",") != "aa01" {
		t.Errorf("parsed %+v", cd)
	}

	invalid := map[string][]byte{"empty": nil, "garbage": []byte("not automerge")}

	// a change whose dependency is missing
	early := clientPage(t, "aa01", "a")
	saved := early.Save()
	if err = early.Path(ContentKey).Text().Append("b"); err != nil {
		t.Fatal(err)
	}
	if _, err = early.Commit("b"); err != nil {
		t.Fatal(err)
	}
	if err = early.Path(ContentKey).Text().Append("c"); err != nil {
		t.Fatal(err)
	}
	last, err := early.Commit("c")
	if err != nil {
		t.Fatal(err)
	}
	change, err := early.Change(last)
	if err != nil {
		t.Fatal(err)
	}
	invalid["missing change"] = append(append([]byte{}, saved...), change.Save()...)

	// two actors put content at the same time
	a := clientPage(t, "aa01", "a")
	if _, err = a.Merge(clientPage(t, "bb02", "b")); err != nil {
		t.Fatal(err)
	}
	invalid["conflicting content"] = a.Save()

	other := clientPage(t, "aa01", "a")
	if err = other.Path("title").Set("x"); err != nil {
		t.Fatal(err)
	}
	if _, err = other.Commit("title"); err != nil {
		t.Fatal(err)
	}
	invalid["another root key"] = other.Save()

	notText := automerge.New()
	if err = notText.Path(ContentKey).Set("a string"); err != nil {
		t.Fatal(err)
	}
	if _, err = notText.Commit("x"); err != nil {
		t.Fatal(err)
	}
	invalid["content is no text"] = notText.Save()
	invalid["carriage return"] = clientPage(t, "aa01", "a\r\nb").Save()
	defer func(n int, l int) { maxClientDocumentChanges, maxClientDocumentText = n, l }(maxClientDocumentChanges, maxClientDocumentText)
	maxClientDocumentChanges, maxClientDocumentText = 2, 10
	invalid["too long"] = clientPage(t, "aa01", strings.Repeat("a", 11)).Save()
	many := clientPage(t, "aa01", "a")
	for range 2 {
		if err = many.Path(ContentKey).Text().Append("x"); err != nil {
			t.Fatal(err)
		}
		if _, err = many.Commit("x"); err != nil {
			t.Fatal(err)
		}
	}
	invalid["too many changes"] = many.Save()

	for name, state := range invalid {
		if _, err := ParseClientDocument(state); !errors.Is(err, ErrInvalidDocument) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A small state that holds many operations (insert, then delete) is rejected before it is
// loaded, by counting the runs of its columns
func TestParseClientDocumentBombs(t *testing.T) {
	defer func(ops int) { maxClientDocumentOps = ops }(maxClientDocumentOps)
	maxClientDocumentOps = 100_000

	bomb := clientPage(t, "aa01", "")
	if err := bomb.Path(ContentKey).Text().Insert(0, strings.Repeat("a", 300_000)); err != nil {
		t.Fatal(err)
	}
	if _, err := bomb.Commit("insert"); err != nil {
		t.Fatal(err)
	}
	if err := bomb.Path(ContentKey).Text().Delete(0, 300_000); err != nil {
		t.Fatal(err)
	}
	if _, err := bomb.Commit("delete"); err != nil {
		t.Fatal(err)
	}
	state := bomb.Save()
	if len(state) > 4096 {
		t.Fatalf("the bomb has %d bytes", len(state))
	}
	_, err := ParseClientDocument(state)
	if !errors.Is(err, ErrInvalidDocument) || !strings.Contains(err.Error(), "more than 100000 rows") {
		t.Errorf("insert and delete: %v", err)
	}

	// the same operations as a change after a small document
	small := clientPage(t, "aa01", "a")
	head := small.Save()
	if err = small.Path(ContentKey).Text().Insert(0, strings.Repeat("b", 300_000)); err != nil {
		t.Fatal(err)
	}
	hash, err := small.Commit("insert")
	if err != nil {
		t.Fatal(err)
	}
	change, err := small.Change(hash)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = ParseClientDocument(append(append([]byte{}, head...), change.Save()...)); !errors.Is(err, ErrInvalidDocument) ||
		!strings.Contains(err.Error(), "rows") {
		t.Errorf("a change: %v", err)
	}

	// many actors, each with one change
	actors := clientPage(t, "aa01", "")
	for i := range maxClientDocumentActors {
		if err = actors.SetActorID(fmt.Sprintf("%04x", 0x1000+i)); err != nil {
			t.Fatal(err)
		}
		if err = actors.Path(ContentKey).Text().Append("x"); err != nil {
			t.Fatal(err)
		}
		if _, err = actors.Commit("x"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = ParseClientDocument(actors.Save()); !errors.Is(err, ErrInvalidDocument) || !strings.Contains(err.Error(), "actors") {
		t.Errorf("65 actors: %v", err)
	}
}

// The scan counts the operations and changes of documents, changes and compressed changes
func TestScanDocument(t *testing.T) {
	doc := clientPage(t, "aa01", "hello")
	head := doc.Save()
	if err := doc.Path(ContentKey).Text().Append(strings.Repeat("x", 2000)); err != nil {
		t.Fatal(err)
	}
	hash, err := doc.Commit("more")
	if err != nil {
		t.Fatal(err)
	}
	change, err := doc.Change(hash)
	if err != nil {
		t.Fatal(err)
	}
	lim := docLimits{ops: 1 << 30, changes: 1 << 30, actors: 64, inflated: 1 << 30}
	counts, err := scanDocument(append(append([]byte{}, head...), change.Save()...), lim)
	if err != nil {
		t.Fatal(err)
	}
	// makeText and 5 characters, then 2000 characters
	if counts.ops != 2006 || counts.changes != 2 {
		t.Errorf("counts %+v", counts)
	}
	if _, err = automerge.Load(append(append([]byte{}, head...), change.Save()...)); err != nil {
		t.Fatal(err)
	}
	// a saved document deflates its columns of values
	counts, err = scanDocument(doc.Save(), lim)
	if err != nil || counts.inflated < 2000 || counts.ops != 2006 {
		t.Errorf("saved document: %+v %v", counts, err)
	}
	lim.inflated = 100
	if _, err = scanDocument(doc.Save(), lim); err == nil || !strings.Contains(err.Error(), "inflated") {
		t.Errorf("inflated limit: %v", err)
	}
	if _, err = scanDocument(head[:len(head)-3], docLimits{ops: 10, changes: 10, actors: 1, inflated: 10}); err == nil {
		t.Error("a truncated state passes")
	}
}

// compressChange makes a compressed change chunk (type 2) of a change chunk, as Automerge reads
// it: the contents deflated, the checksum of the change kept
func compressChange(t *testing.T, chunk []byte) []byte {
	t.Helper()
	r := &reader{b: chunk}
	r.bytes(4)
	sum := r.bytes(4)
	r.byte()
	body := r.bytes(int(r.uleb()))
	if r.err != nil {
		t.Fatal(r.err)
	}
	var buf bytes.Buffer
	w, err := flate.NewWriter(&buf, flate.BestCompression)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write(body)
	_ = w.Close()
	out := append(append(append([]byte{}, chunkMagic...), sum...), chunkCompressed)
	for l := buf.Len(); ; {
		b := byte(l & 0x7f)
		if l >>= 7; l == 0 {
			out = append(out, b)
			break
		}
		out = append(out, b|0x80)
	}
	return append(out, buf.Bytes()...)
}

// The scan reads compressed changes as Automerge does
func TestScanCompressedChange(t *testing.T) {
	doc := clientPage(t, "aa01", "hello")
	head := doc.Save()
	if err := doc.Path(ContentKey).Text().Append(strings.Repeat("x", 2000)); err != nil {
		t.Fatal(err)
	}
	if _, err := doc.Commit("more"); err != nil {
		t.Fatal(err)
	}
	state := append(append([]byte{}, head...), compressChange(t, doc.SaveIncremental())...)
	loaded, err := automerge.Load(state)
	if err != nil {
		t.Fatal(err)
	}
	if text, _ := loaded.Path(ContentKey).Text().Get(); len(text) != 2005 {
		t.Fatalf("loaded %d characters", len(text))
	}
	counts, err := scanDocument(state, docLimits{ops: 1 << 30, changes: 1 << 30, actors: 64, inflated: 1 << 30})
	if err != nil || counts.ops != 2006 || counts.changes != 2 || counts.inflated < 2000 {
		t.Errorf("counts %+v %v", counts, err)
	}
	if _, err = scanDocument(state, docLimits{ops: 2005, changes: 10, actors: 64, inflated: 1 << 30}); err == nil {
		t.Error("the operations of the compressed change are not counted")
	}
}

// uleb appends an unsigned LEB128 number
func uleb(b []byte, v int) []byte {
	for {
		c := byte(v & 0x7f)
		if v >>= 7; v == 0 {
			return append(b, c)
		}
		b = append(b, c|0x80)
	}
}

// docChunk makes a document chunk without actors and heads whose change column list has the
// given columns, each with data
func docChunk(columns int, spec int, data []byte) []byte {
	var body []byte
	body = uleb(body, 0) // actors
	body = uleb(body, 0) // heads
	body = uleb(body, columns)
	for range columns {
		body = uleb(uleb(body, spec), len(data))
	}
	body = uleb(body, 0) // operation columns
	for range columns {
		body = append(body, data...)
	}
	out := append(append([]byte{}, chunkMagic...), 0, 0, 0, 0, chunkDocument)
	return append(uleb(out, len(body)), body...)
}

// The scan itself is bounded: the columns of a list, the chunks, the deflated parts
func TestScanBounds(t *testing.T) {
	lim := docLimits{ops: 1 << 20, changes: 1 << 20, actors: 64, inflated: 16 << 20}
	var empty bytes.Buffer
	w, _ := flate.NewWriter(&empty, flate.BestCompression)
	_ = w.Close()
	deflated := columnDeflate | columnActor

	if _, err := scanDocument(docChunk(700, deflated, empty.Bytes()), lim); err == nil || !strings.Contains(err.Error(), "columns") {
		t.Errorf("700 columns: %v", err)
	}
	// a list of three million columns that the bytes do not hold: nothing is allocated for it
	truncated := append(append([]byte{}, chunkMagic...), 0, 0, 0, 0, chunkDocument)
	body := uleb(uleb(uleb(nil, 0), 0), 3_000_000)
	truncated = append(uleb(truncated, len(body)), body...)
	if _, err := scanDocument(truncated, lim); err == nil {
		t.Error("a truncated column list passes")
	}
	// 64 deflated columns are fine, 100 such chunks are too many deflated parts
	one := docChunk(64, deflated, empty.Bytes())
	if _, err := scanDocument(one, lim); err != nil {
		t.Errorf("64 deflated columns: %v", err)
	}
	if _, err := scanDocument(bytes.Repeat(one, 100), lim); err == nil || !strings.Contains(err.Error(), "deflated") {
		t.Errorf("6400 deflated columns: %v", err)
	}
	if _, err := scanDocument(bytes.Repeat(docChunk(0, 0, nil), maxScanChunks+1), lim); err == nil || !strings.Contains(err.Error(), "chunks") {
		t.Errorf("too many chunks: %v", err)
	}
}
