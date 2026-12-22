package collab

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/auth"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
	automerge "github.com/automerge/automerge-go"
)

// renameStore is a Reservations with the rename records of one page
type renameStore struct {
	renameStub
	records []RenameRecord
	// onStore runs before a store, an error refuses it
	onStore func() error
}

func (r *renameStore) RenameRecords(string) []RenameRecord {
	out := make([]RenameRecord, len(r.records))
	for i := range r.records {
		out[i] = r.records[i].Clone()
	}
	return out
}

func (r *renameStore) StoreRenames(records []RenameRecord) error {
	if r.onStore != nil {
		if err := r.onStore(); err != nil {
			return err
		}
	}
	for _, n := range records {
		for i := range r.records {
			if r.records[i].ActorID == n.ActorID {
				r.records[i] = n.Clone()
			}
		}
	}
	return nil
}

const renamedLink = "[A](guide/beete.md)\n"

// renameEnv is a server with one rename record of the actor "aaaa" in index.md. Nobody has the
// page open, so every run loads it from its state.
type renameEnv struct {
	t     *testing.T
	s     *SyncServer
	d     *wiki.Document
	store *renameStore
	uuid  string
}

func newRenameEnv(t *testing.T) *renameEnv {
	t.Helper()
	s, d, _ := historyServer(t)
	store := &renameStore{records: []RenameRecord{{ReservationID: "r", ActorID: "aaaa", PagePath: "index.md",
		From: []string{"guide/beete.md"}, Final: "guide/beete-2.md"}}}
	s.SetReservations(store)
	e := &renameEnv{t: t, s: s, d: d, store: store}
	if err := s.actors.store.StoreActorBinding("aaaa", auth.ActorBinding{Subject: "acc"}); err != nil {
		t.Fatal(err)
	}
	s.actors.actors["aaaa"] = auth.ActorBinding{Subject: "acc"}
	e.edit(func(*automerge.Doc) {})
	e.uuid = s.store.Meta("index.md").UUID
	return e
}

// edit changes the document as a client does and saves it
func (e *renameEnv) edit(f func(doc *automerge.Doc)) {
	e.t.Helper()
	if err := e.s.withSession(e.d, func(ds *docSession) error {
		f(ds.doc)
		ds.scheduleFlushLocked()
		return nil
	}); err != nil {
		e.t.Fatal(err)
	}
}

// copyDoc returns the copy of the page of a client with the actor
func (e *renameEnv) copyDoc(actor string) *automerge.Doc {
	e.t.Helper()
	var out *automerge.Doc
	e.edit(func(doc *automerge.Doc) {
		fork, err := doc.Fork()
		if err == nil {
			err = fork.SetActorID(actor)
		}
		if err != nil {
			e.t.Fatal(err)
		}
		out = fork
	})
	return out
}

func (e *renameEnv) merge(client *automerge.Doc) {
	e.t.Helper()
	e.edit(func(doc *automerge.Doc) {
		if _, err := doc.Merge(client); err != nil {
			e.t.Fatal(err)
		}
	})
}

func (e *renameEnv) text() string {
	e.t.Helper()
	text, _, err := e.s.ReadContent(e.d)
	if err != nil {
		e.t.Fatal(err)
	}
	return text
}

// run runs the worker until there is no job to wait for
func (e *renameEnv) run() renameOutcome {
	e.t.Helper()
	for range 10 {
		outcome, job := e.s.runRenames(e.uuid, e.store.RenameRecords(e.uuid))
		if outcome != renameWait {
			return outcome
		}
		<-job.done
		if job.err != nil {
			e.t.Fatal(job.err)
		}
	}
	e.t.Fatal("the worker waits for one job after another")
	return renameFailed
}

func commitText(t *testing.T, doc *automerge.Doc, f func(text *automerge.Text) error) {
	t.Helper()
	if err := f(doc.Path(ContentKey).Text()); err != nil {
		t.Fatal(err)
	}
	if _, err := doc.Commit("edit"); err != nil {
		t.Fatal(err)
	}
}

func appendTo(t *testing.T, doc *automerge.Doc, s string) {
	t.Helper()
	commitText(t, doc, func(text *automerge.Text) error { return text.Append(s) })
}

// takeBack deletes the "-2" of the first corrected link
func takeBack(t *testing.T, doc *automerge.Doc) {
	t.Helper()
	text, err := ContentText(doc)
	if err != nil {
		t.Fatal(err)
	}
	at := strings.Index(text, "-2")
	if at < 0 {
		t.Fatalf("no corrected link in %q", text)
	}
	commitText(t, doc, func(text *automerge.Text) error { return text.Delete(at, 2) })
}

// A crash anywhere in a run leaves a state from which the next run ends as if nothing had
// happened: the link is corrected once, and stays when its author takes the correction back
// before the next run
func TestRenameCrash(t *testing.T) {
	type snapshot struct {
		state   []byte
		meta    *DocumentMeta
		file    []byte
		records []RenameRecord
	}
	for _, late := range []bool{false, true} {
		for crash := range 4 {
			t.Run(fmt.Sprintf("late=%v crash=%d", late, crash), func(t *testing.T) {
				e := newRenameEnv(t)
				if late {
					// the link arrives after the marker, so the correction is no marker itself
					client := e.copyDoc("aaaa")
					appendTo(t, client, renamedLink)
					if e.run() != renameDone {
						t.Fatal("the first run failed")
					}
					e.merge(client)
				} else {
					e.edit(func(doc *automerge.Doc) {
						if err := doc.SetActorID("aaaa"); err != nil {
							t.Fatal(err)
						}
						appendTo(t, doc, renamedLink)
					})
				}
				take := func() snapshot {
					meta, state, err := e.s.store.Load("index.md")
					if err != nil {
						t.Fatal(err)
					}
					file, err := os.ReadFile(e.d.Path)
					if err != nil {
						t.Fatal(err)
					}
					return snapshot{state: state, meta: meta, file: file, records: e.store.RenameRecords("")}
				}
				// just before each of the two stores of a run, and at its end
				var points []snapshot
				e.store.onStore = func() error {
					points = append(points, take())
					return nil
				}
				if e.run() != renameDone || len(points) != 2 {
					t.Fatalf("%d stores", len(points))
				}
				points = append(points, take())
				// after the first store, before the state was saved: the old state, the new record
				between := points[0]
				between.records = points[1].records
				points = slices.Insert(points, 1, between)

				e.store.onStore = nil
				p := points[crash]
				if err := e.s.store.Save(p.meta, p.state); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(e.d.Path, p.file, 0o600); err != nil {
					t.Fatal(err)
				}
				e.store.records = p.records
				e.s.renames.dropLineages(e.uuid)

				corrected := strings.HasSuffix(e.text(), "[A](guide/beete-2.md)\n")
				if corrected != (crash >= 2) {
					t.Fatalf("the change is made after the store: %q", e.text())
				}
				want := "[A](guide/beete-2.md)\n"
				if corrected {
					e.edit(func(doc *automerge.Doc) {
						if err := doc.SetActorID("aaaa"); err != nil {
							t.Fatal(err)
						}
						takeBack(t, doc)
					})
					want = renamedLink
				}
				for range 3 {
					if e.run() != renameDone {
						t.Fatal("the run after the crash failed")
					}
				}
				if got := e.text(); !strings.HasSuffix(got, want) || strings.Count(got, "beete") != 1 {
					t.Errorf("text %q, want the end %q", got, want)
				}
				if r := e.store.records[0]; r.Pending != nil || len(r.Markers) != 1 {
					t.Errorf("record %+v", r)
				}
			})
		}
	}
}

// A run that cannot store its records changes nothing, and one that cannot save the page either
// is made up for by the next one
func TestRenameStoreFails(t *testing.T) {
	e := newRenameEnv(t)
	e.edit(func(doc *automerge.Doc) {
		if err := doc.SetActorID("aaaa"); err != nil {
			t.Fatal(err)
		}
		appendTo(t, doc, renamedLink)
	})
	before := e.text()
	e.store.onStore = func() error { return errors.New("refused") }
	if e.run() != renameFailed || e.text() != before {
		t.Errorf("text %q", e.text())
	}
	e.store.onStore = func() error { return ErrRenameChanged }
	if e.run() != renameDone || e.text() != before {
		t.Errorf("text %q", e.text())
	}
	e.store.onStore = nil
	if e.run() != renameDone || !strings.HasSuffix(e.text(), "[A](guide/beete-2.md)\n") {
		t.Errorf("text %q", e.text())
	}
}

// An older state of the page came back, without the marker: links are left alone, without an error
// and without one change after the other. When a client brings the marker back, it counts again.
func TestRenameMarkerLost(t *testing.T) {
	e := newRenameEnv(t)
	meta, old, err := e.s.store.Load("index.md")
	if err != nil {
		t.Fatal(err)
	}
	client := e.copyDoc("aaaa")
	if e.run() != renameDone {
		t.Fatal("the first run failed")
	}
	marked := e.copyDoc("bbbb")
	if err = e.s.store.Save(meta, old); err != nil {
		t.Fatal(err)
	}
	e.s.renames.dropLineages(e.uuid)
	appendTo(t, client, renamedLink)
	e.merge(client)
	for range 3 {
		if e.run() != renameDone {
			t.Fatal("the run failed")
		}
	}
	if got := e.text(); !strings.HasSuffix(got, renamedLink) {
		t.Errorf("text %q", got)
	}
	n := e.changes()
	if e.run() != renameDone || e.changes() != n {
		t.Error("another change")
	}
	e.merge(marked)
	if e.run() != renameDone || !strings.HasSuffix(e.text(), "[A](guide/beete-2.md)\n") {
		t.Errorf("with the marker again: %q", e.text())
	}
}

func (e *renameEnv) changes() int {
	e.t.Helper()
	n := 0
	e.edit(func(doc *automerge.Doc) {
		changes, err := doc.Changes()
		if err != nil {
			e.t.Fatal(err)
		}
		n = len(changes)
	})
	return n
}

// The records of a server without markers: the first run corrects what that server would have
// corrected, links it had not looked at yet, and leaves those it had left
func TestRenameRecordsWithoutMarkers(t *testing.T) {
	e := newRenameEnv(t)
	e.edit(func(doc *automerge.Doc) {
		if err := doc.SetActorID("aaaa"); err != nil {
			t.Fatal(err)
		}
		appendTo(t, doc, "[Zurück](guide/beete.md)\n")
		e.store.records[0].Heads = formatHeads(doc.Heads())
		appendTo(t, doc, "\nText\n\n[Neu](guide/beete.md)\n")
	})
	if e.run() != renameDone {
		t.Fatal("the run failed")
	}
	if got := e.text(); !strings.HasSuffix(got, "[Zurück](guide/beete.md)\n\nText\n\n[Neu](guide/beete-2.md)\n") {
		t.Errorf("text %q", got)
	}
	// heads the document does not have: nobody can tell, so nothing is changed
	e = newRenameEnv(t)
	e.store.records[0].Heads = []string{strings.Repeat("ab", 32)}
	e.edit(func(doc *automerge.Doc) {
		if err := doc.SetActorID("aaaa"); err != nil {
			t.Fatal(err)
		}
		appendTo(t, doc, renamedLink)
	})
	if e.run() != renameDone || !strings.HasSuffix(e.text(), renamedLink) {
		t.Errorf("text %q", e.text())
	}
}

// After a lot of changes since the marker, the history is read by a job, also for a page nobody
// has open, with the same result: the late link is corrected, the later one is not
func TestRenameLongHistory(t *testing.T) {
	e := newRenameEnv(t)
	client := e.copyDoc("aaaa")
	if e.run() != renameDone {
		t.Fatal("the first run failed")
	}
	appendTo(t, client, "[Spät](guide/beete.md)\n")
	e.edit(func(doc *automerge.Doc) {
		if err := doc.SetActorID("cccc"); err != nil {
			t.Fatal(err)
		}
		for range renameInlineOperations + 1 {
			appendTo(t, doc, "x")
		}
		appendTo(t, doc, "\n")
	})
	e.merge(client)
	outcome, job := e.s.runRenames(e.uuid, e.store.RenameRecords(e.uuid))
	if outcome != renameWait || job == nil {
		t.Fatalf("the history was read under the lock: %v", outcome)
	}
	<-job.done
	if e.run() != renameDone || !strings.Contains(e.text(), "[Spät](guide/beete-2.md)\n") {
		t.Fatalf("text %q", e.text())
	}
	if e.store.records[0].Finished() {
		t.Error("finished before the client knows")
	}
	client = e.copyDoc("aaaa")
	appendTo(t, client, renamedLink)
	e.merge(client)
	if e.run() != renameDone || !strings.HasSuffix(e.text(), renamedLink) {
		t.Errorf("text %q", e.text())
	}
	if !e.store.records[0].Finished() {
		t.Errorf("not finished: %+v", e.store.records[0])
	}
	e.s.applyRenames(e.uuid)
	if got := e.s.renames.lineagesOf(e.uuid); got != nil {
		t.Errorf("still in memory: %v", got)
	}
}

// Page and marker of a copied record: nobody looked at the operations of the new actor yet
func TestRenameRecordForActor(t *testing.T) {
	r := RenameRecord{ActorID: "aaaa", From: []string{"a.md"}, Markers: []RenameMarker{{Change: "c", Paths: []string{"a.md"}, Seen: 9, Known: 5}}}
	if !r.Finished() {
		t.Error("not finished")
	}
	c := r.Clone()
	c.ForActor("bbbb")
	if c.Finished() || c.Markers[0].Seen != 0 || r.Markers[0].Seen != 9 {
		t.Errorf("copy %+v, original %+v", c, r)
	}
	c = r.Clone()
	c.ForgetPath("a.md")
	if got := c.unmarked(); !slices.Equal(got, []string{"a.md"}) {
		t.Errorf("unmarked %v", got)
	}
}

// BenchmarkRenameLineage measures reading the history since a marker, 50000 changes
func BenchmarkRenameLineage(b *testing.B) {
	doc := automerge.New()
	_ = doc.Path(ContentKey).Set(automerge.NewText("x\n"))
	marker, _ := doc.Commit("import")
	for i := range 50000 {
		_ = doc.Path(ContentKey).Text().Insert(i/2, "x")
		_, _ = doc.Commit("edit")
	}
	saved := doc.Save()
	b.Run("job", func(b *testing.B) {
		for range b.N {
			if _, err := computeLineages(saved, []automerge.ChangeHash{marker}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("save under the lock", func(b *testing.B) {
		for range b.N {
			doc.Save()
		}
	})
	b.Run("ten more changes under the lock", func(b *testing.B) {
		lineages, err := computeLineages(saved, []automerge.ChangeHash{marker})
		if err != nil {
			b.Fatal(err)
		}
		for range b.N {
			for range 10 {
				_ = doc.Path(ContentKey).Text().Insert(0, "y")
				_, _ = doc.Commit("edit")
			}
			start := time.Now()
			for _, l := range lineages {
				if err := l.advance(doc); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(time.Since(start).Microseconds()), "µs/advance")
		}
	})
}
