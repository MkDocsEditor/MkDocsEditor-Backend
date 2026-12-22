package collab

import (
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"

	automerge "github.com/automerge/automerge-go"
)

// The wrappers of third_party/automerge-go that the rename worker uses return the right values,
// for characters of any width, and errors outside of the text
func TestAutomergeWrappers(t *testing.T) {
	doc := automerge.New()
	if err := doc.SetActorID("aaaa"); err != nil {
		t.Fatal(err)
	}
	if last, err := doc.LastLocalChange(); err != nil || last != nil {
		t.Errorf("last change of an empty document: %v %v", last, err)
	}
	if err := doc.Path(ContentKey).Set(automerge.NewText("ü😀a")); err != nil {
		t.Fatal(err)
	}
	if _, err := doc.Commit("one"); err != nil {
		t.Fatal(err)
	}
	if err := doc.SetActorID("bbbb"); err != nil {
		t.Fatal(err)
	}
	if last, err := doc.LastLocalChange(); err != nil || last != nil {
		t.Errorf("last change of an actor without one: %v %v", last, err)
	}
	commitText(t, doc, func(text *automerge.Text) error { return text.Insert(2, "b") })
	last, err := doc.LastLocalChange()
	if err != nil || last == nil || last.ActorID() != "bbbb" || last.StartOp() != last.MaxOp() {
		t.Fatalf("last change %+v %v", last, err)
	}
	text := doc.Path(ContentKey).Text()
	ops, err := text.InsertedBy(0, 4)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"aaaa", "aaaa", "bbbb", "aaaa"} {
		if ops[i].ActorID != want {
			t.Errorf("character %d by %+v, want %s", i, ops[i], want)
		}
	}
	if ops[2].Counter != last.StartOp() || ops[3].Counter != ops[1].Counter+1 {
		t.Errorf("counters %+v", ops)
	}
	if got, err := text.InsertedBy(4, 4); err != nil || len(got) != 0 {
		t.Errorf("an empty range: %v %v", got, err)
	}
	for _, r := range [][2]int{{-1, 1}, {0, 5}, {3, 2}} {
		if _, err = text.InsertedBy(r[0], r[1]); err == nil {
			t.Errorf("range %v gives no error", r)
		}
	}
	hash, err := doc.Commit("empty", automerge.CommitOptions{AllowEmpty: true})
	if err != nil {
		t.Fatal(err)
	}
	if ch, err := doc.Change(hash); err != nil || ch.MaxOp()+1 != ch.StartOp() {
		t.Errorf("an empty change: %v %v", ch, err)
	}
}

// residentMemory returns the resident memory of the process in bytes, 0 where it is not known
func residentMemory(t *testing.T) int {
	t.Helper()
	data, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0
	}
	pages, err := strconv.Atoi(strings.Fields(string(data))[1])
	if err != nil {
		t.Fatal(err)
	}
	return pages * os.Getpagesize()
}

// The memory of the C library is freed once and not used after that: the values stay right with
// garbage collections all along, also when nothing but the change is left of its document, and the
// memory of the process does not grow
func TestAutomergeWrappersMemory(t *testing.T) {
	round := func() {
		doc := automerge.New()
		if err := doc.SetActorID("cafe"); err != nil {
			t.Fatal(err)
		}
		if err := doc.Path(ContentKey).Set(automerge.NewText(strings.Repeat("abcdefghij", 20))); err != nil {
			t.Fatal(err)
		}
		if _, err := doc.Commit("one"); err != nil {
			t.Fatal(err)
		}
		last, err := doc.LastLocalChange()
		if err != nil {
			t.Fatal(err)
		}
		ops, err := doc.Path(ContentKey).Text().InsertedBy(0, 200)
		if err != nil {
			t.Fatal(err)
		}
		doc = nil
		runtime.GC()
		for i, op := range ops {
			if op.ActorID != "cafe" || op.Counter != uint64(i)+2 {
				t.Fatalf("operation %d: %+v", i, op)
			}
		}
		if last.StartOp() != 1 || last.MaxOp() != 201 || last.ActorID() != "cafe" || last.Message() != "one" {
			t.Fatalf("change %d-%d by %s", last.StartOp(), last.MaxOp(), last.ActorID())
		}
	}
	rounds := 1500
	if testing.Short() {
		rounds = 100
	}
	for range rounds / 3 {
		round()
	}
	before := residentMemory(t)
	for range rounds {
		round()
	}
	// 1500 rounds make 300000 results: 100 bytes left of each would be 30 MB
	if grown := residentMemory(t) - before; before > 0 && grown > 20<<20 {
		t.Errorf("the memory grew by %d MB", grown>>20)
	}
}
