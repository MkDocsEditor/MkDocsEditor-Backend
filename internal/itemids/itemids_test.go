package itemids

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

// clock is a settable time for the registry
type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func openTest(t *testing.T, dir string, c *clock) *Registry {
	t.Helper()
	r, err := open(dir, c.now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

func entries(pairs ...string) []Entry {
	out := []Entry{{Path: "", Type: TypeSection}}
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, Entry{Path: pairs[i], Type: pairs[i+1]})
	}
	return out
}

func isUUID(id string) bool {
	u, err := uuid.Parse(id)
	return err == nil && u.String() == id && u.Version() == 4
}

func TestReconcileKeepsIDs(t *testing.T) {
	c := &clock{time.Unix(1000, 0)}
	r := openTest(t, t.TempDir(), c)
	tree := entries("a", TypeSection, "a/b.md", TypeDocument, "a/c.png", TypeResource)
	ids := r.Reconcile(tree)
	if ids[""] != RootID || !isUUID(ids["a"]) || !isUUID(ids["a/b.md"]) || ids["a"] == ids["a/b.md"] {
		t.Fatalf("ids: %v", ids)
	}
	again := r.Reconcile(tree)
	for p, id := range ids {
		if again[p] != id {
			t.Errorf("%s: %s, then %s", p, id, again[p])
		}
	}
}

// A vanished item stays a candidate for its path during the grace period, then becomes a
// tombstone; a file that comes back at its path gets its id back even then (rule 4.5)
func TestReconcileMissingAndRestore(t *testing.T) {
	c := &clock{time.Unix(1000, 0)}
	dir := t.TempDir()
	r := openTest(t, dir, c)
	ids := r.Reconcile(entries("x.md", TypeDocument))
	id := ids["x.md"]

	r.Reconcile(entries())
	c.t = c.t.Add(MissingGrace / 2)
	if got := r.Reconcile(entries("x.md", TypeDocument)); got["x.md"] != id {
		t.Error("a file that came back within the grace period got a new id")
	}
	r.Reconcile(entries())
	c.t = c.t.Add(MissingGrace + time.Second)
	r.Reconcile(entries())
	if _, _, ok := r.Path(id); ok || !r.Exists(id) {
		t.Fatal("the vanished item is no tombstone")
	}
	// after a restart too
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	r = openTest(t, dir, c)
	if got := r.Reconcile(entries("x.md", TypeDocument)); got["x.md"] != id {
		t.Error("a deleted file that came back got a new id")
	}
	// another type at the path is a new item
	r.Reconcile(entries())
	c.t = c.t.Add(MissingGrace + time.Second)
	r.Reconcile(entries())
	if got := r.Reconcile(entries("x.md", TypeSection)); got["x.md"] == id {
		t.Error("a folder got the id of a document")
	}
}

// A missing row does not block its path: another type or a creation of the server takes it, and
// the row becomes a tombstone at once
func TestMissingRowDoesNotBlock(t *testing.T) {
	c := &clock{time.Unix(1000, 0)}
	r := openTest(t, t.TempDir(), c)
	id := r.Reconcile(entries("n", TypeSection))["n"]
	r.Reconcile(entries())
	other := r.Reconcile(entries("n", TypeResource))["n"]
	if other == id {
		t.Fatal("a file took the id of a folder")
	}
	if _, _, ok := r.Path(id); ok {
		t.Error("the folder is live")
	}

	doc := r.Reconcile(entries("d.md", TypeDocument))["d.md"]
	r.Reconcile(entries())
	op, err := r.BeginCreate(TypeDocument, "d.md", NewID(), OriginServer, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = r.Finish(op); err != nil {
		t.Fatal(err)
	}
	if got := r.Reconcile(entries("d.md", TypeDocument))["d.md"]; got != op.ItemID || got == doc {
		t.Errorf("created page got %s, the missing one was %s", got, doc)
	}
}

// A creation of the server always makes a new item, also at the path of a deleted one
func TestCreateAtDeletedPath(t *testing.T) {
	c := &clock{time.Unix(1000, 0)}
	r := openTest(t, t.TempDir(), c)
	old := r.Reconcile(entries("p.md", TypeDocument))["p.md"]
	del, err := r.BeginDelete(TypeDocument, "p.md")
	if err != nil {
		t.Fatal(err)
	}
	if err = r.Finish(del); err != nil {
		t.Fatal(err)
	}
	r.Reconcile(entries())

	op, err := r.BeginCreate(TypeDocument, "p.md", NewID(), OriginServer, "")
	if err != nil {
		t.Fatal(err)
	}
	// a build sees the file before the operation ends
	got := r.Reconcile(entries("p.md", TypeDocument))["p.md"]
	r.Done(op)
	if got != op.ItemID || got == old {
		t.Errorf("the new page got %s (old %s, announced %s)", got, old, op.ItemID)
	}
}

// A build during a move (after the rename, before Apply) keeps the ids; Cancel reverts an
// applied move and its history
func TestMoveOps(t *testing.T) {
	c := &clock{time.Unix(1000, 0)}
	r := openTest(t, t.TempDir(), c)
	ids := r.Reconcile(entries("a", TypeSection, "a/x.md", TypeDocument))
	op, err := r.BeginMove(TypeSection, "a", "b", "acc")
	if err != nil {
		t.Fatal(err)
	}
	// not renamed yet
	if got := r.Reconcile(entries("a", TypeSection, "a/x.md", TypeDocument)); got["a/x.md"] != ids["a/x.md"] {
		t.Fatal("the announcement alone changed something")
	}
	// renamed, a watcher build before Apply
	moved := r.Reconcile(entries("b", TypeSection, "b/x.md", TypeDocument))
	if moved["b"] != ids["a"] || moved["b/x.md"] != ids["a/x.md"] {
		t.Fatalf("ids after the move: %v, before %v", moved, ids)
	}
	if err = r.Apply(op); err != nil {
		t.Fatal(err)
	}
	if got := r.MovedFrom("a/x.md"); !slices.Equal(got, []string{ids["a/x.md"]}) {
		t.Errorf("history: %v", got)
	}
	// a later step fails: the undo reverts the registry before the rename back
	r.Cancel(op)
	if p, _, _ := r.Path(ids["a/x.md"]); p != "a/x.md" {
		t.Errorf("after the undo: %s", p)
	}
	if got := r.MovedFrom("a/x.md"); len(got) != 0 {
		t.Errorf("history after the undo: %v", got)
	}
	if got := r.Reconcile(entries("a", TypeSection, "a/x.md", TypeDocument)); got["a/x.md"] != ids["a/x.md"] {
		t.Error("the undo changed the id")
	}

	// a move that succeeds, also with a reserved file along
	op, err = r.BeginMove(TypeSection, "a", "c", "acc")
	if err != nil {
		t.Fatal(err)
	}
	if err = r.Apply(op); err != nil {
		t.Fatal(err)
	}
	r.RecordMove(op, TypeResource, "pending-id", "a/p.png", "c/p.png")
	r.Done(op)
	if got := r.Reconcile(entries("c", TypeSection, "c/x.md", TypeDocument)); got["c/x.md"] != ids["a/x.md"] {
		t.Error("the move changed the id")
	}
	if got := r.MovedFrom("a/p.png"); !slices.Equal(got, []string{"pending-id"}) {
		t.Errorf("history of the reserved file: %v", got)
	}
}

// At the start, an operation whose effect is on disk is applied and reported, others are
// dropped; a leftover operation never applies to a later change outside the server
func TestStartupOps(t *testing.T) {
	c := &clock{time.Unix(1000, 0)}
	dir := t.TempDir()
	r := openTest(t, dir, c)
	ids := r.Reconcile(entries("a.md", TypeDocument, "b.md", TypeDocument, "c.md", TypeDocument))
	if _, err := r.BeginMove(TypeDocument, "a.md", "a2.md", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := r.BeginMove(TypeDocument, "b.md", "b2.md", ""); err != nil {
		t.Fatal(err)
	}
	created := NewID()
	if _, err := r.BeginCreate(TypeDocument, "new.md", created, OriginServer, ""); err != nil {
		t.Fatal(err)
	}
	// the crash: a.md was renamed, b.md not, new.md was written
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	r = openTest(t, dir, c)
	got := r.Reconcile(entries("a2.md", TypeDocument, "b.md", TypeDocument, "c.md", TypeDocument, "new.md", TypeDocument))
	if got["a2.md"] != ids["a.md"] || got["b.md"] != ids["b.md"] || got["new.md"] != created {
		t.Fatalf("after the start: %v, before %v", got, ids)
	}
	if moves := r.StartupMoves(); len(moves) != 1 || moves[0].OldPath != "a.md" || moves[0].NewPath != "a2.md" {
		t.Errorf("startup moves: %+v", moves)
	}
	if len(r.ops) != 0 {
		t.Errorf("operations left: %v", r.ops)
	}
	// b's dropped move does not apply when b.md is renamed on disk later
	after := r.Reconcile(entries("a2.md", TypeDocument, "b2.md", TypeDocument, "c.md", TypeDocument, "new.md", TypeDocument))
	if after["b2.md"] == ids["b.md"] {
		t.Error("a dropped operation applied to an external rename")
	}

	// a slow create (a big upload) is applied by a build and stays the server's until it ends,
	// however long that takes: Finish keeps the item
	slow, err := r.BeginCreate(TypeResource, "slow.png", NewID(), OriginServer, "")
	if err != nil {
		t.Fatal(err)
	}
	c.t = c.t.Add(10 * time.Minute)
	withSlow := entries("a2.md", TypeDocument, "b2.md", TypeDocument, "c.md", TypeDocument, "new.md", TypeDocument, "slow.png", TypeResource)
	if got := r.Reconcile(withSlow); got["slow.png"] != slow.ItemID {
		t.Fatalf("the build during the create: %v", got)
	}
	c.t = c.t.Add(10 * time.Minute)
	r.Reconcile(withSlow)
	if err = r.Finish(slow); err != nil {
		t.Fatal(err)
	}
	if got := r.Reconcile(withSlow); got["slow.png"] != slow.ItemID {
		t.Errorf("after Finish: %v", got)
	}
}

// An applied move whose effect is not on disk at the start is reverted
func TestStartupRevertsAppliedMoveNotOnDisk(t *testing.T) {
	c := &clock{time.Unix(1000, 0)}
	dir := t.TempDir()
	r := openTest(t, dir, c)
	ids := r.Reconcile(entries("a.md", TypeDocument))
	op, err := r.BeginMove(TypeDocument, "a.md", "b.md", "")
	if err != nil {
		t.Fatal(err)
	}
	if err = r.Apply(op); err != nil {
		t.Fatal(err)
	}
	if err = r.Close(); err != nil {
		t.Fatal(err)
	}
	r = openTest(t, dir, c)
	if got := r.Reconcile(entries("a.md", TypeDocument)); got["a.md"] != ids["a.md"] {
		t.Errorf("after the start: %v", got)
	}
	if len(r.MovedFrom("a.md")) != 0 || len(r.StartupMoves()) != 0 {
		t.Error("the reverted move left history")
	}
}

func TestOpenRefusals(t *testing.T) {
	c := &clock{time.Unix(1000, 0)}
	dir := t.TempDir()
	r := openTest(t, dir, c)
	if !r.NeedsSeed() {
		t.Error("a new registry needs no seed")
	}
	if _, err := r.Seed(entries(), Hints{DocsRoot: "/docs"}); err != nil {
		t.Fatal(err)
	}
	if err := r.MarkSeeded(); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	// unreadable
	if err := os.WriteFile(filepath.Join(dir, DatabaseFileName), []byte("this is no database, not at all, really not"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, ext := range []string{"-wal", "-shm"} {
		_ = os.Remove(filepath.Join(dir, DatabaseFileName+ext))
	}
	if r, err := open(dir, c.now); err == nil {
		_ = r.Close()
		t.Error("an unreadable registry was opened")
	}
	// lost
	if err := os.Remove(filepath.Join(dir, DatabaseFileName)); err != nil {
		t.Fatal(err)
	}
	if _, err := open(dir, c.now); !errors.Is(err, ErrLost) {
		t.Errorf("lost registry: %v", err)
	}
	// an empty file where the registry was
	if err := os.WriteFile(filepath.Join(dir, DatabaseFileName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := open(dir, c.now); !errors.Is(err, ErrLost) {
		t.Errorf("empty registry: %v", err)
	}
	// the rebuild starts anew
	if err := PrepareRebuild(dir); err != nil {
		t.Fatal(err)
	}
	r, err := open(dir, c.now)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if !r.NeedsSeed() {
		t.Error("the rebuild needs no seed")
	}
}

func TestSeedMigration(t *testing.T) {
	c := &clock{time.Unix(1000, 0)}
	dir := t.TempDir()
	redirects := []redirectEntry{
		// guide moved to Handbuch, its page with a state
		{Time: time.Unix(10, 0), Type: TypeSection, OldPath: "guide", NewPath: "Handbuch"},
		{Time: time.Unix(10, 0), Type: TypeDocument, OldPath: "guide/a.md", NewPath: "Handbuch/a.md", UUID: "state-a"},
		// a file that moved twice
		{Time: time.Unix(11, 0), Type: TypeResource, OldPath: "x.png", NewPath: "y.png"},
		{Time: time.Unix(12, 0), Type: TypeResource, OldPath: "y.png", NewPath: "z.png"},
		// an item that no longer exists
		{Time: time.Unix(13, 0), Type: TypeDocument, OldPath: "gone.md", NewPath: "deleted.md"},
	}
	data, _ := json.Marshal(redirects)
	if err := os.WriteFile(filepath.Join(dir, redirectsFile), data, 0o600); err != nil {
		t.Fatal(err)
	}
	r := openTest(t, dir, c)
	tree := entries("Handbuch", TypeSection, "Handbuch/a.md", TypeDocument, "z.png", TypeResource, "b.md", TypeDocument)
	assign, err := r.Seed(tree, Hints{
		DocsRoot: "/docs",
		ActiveStates: []StateHint{
			{UUID: "state-a", Path: "Handbuch/a.md"},
			{UUID: "state-orphan", Path: "nothing.md"},
		},
		DeletedStates: []StateHint{
			// a deleted state at a live page without an active state: comes back with the page
			{UUID: "old-b", Path: "b.md", Time: time.Unix(5, 0)},
			// at a live page with its own state: never comes back
			{UUID: "old-a", Path: "Handbuch/a.md", Time: time.Unix(5, 0)},
			// at a free path: tombstones, the newest with the legacy id
			{UUID: "free-1", Path: "free.md", Time: time.Unix(5, 0)},
			{UUID: "free-2", Path: "free.md", Time: time.Unix(6, 0)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ids := r.Reconcile(tree)
	for _, p := range []string{"Handbuch", "Handbuch/a.md", "z.png", "b.md"} {
		if ids[p] != LegacyID("/docs", p) {
			t.Errorf("%s: %s, want the legacy id", p, ids[p])
		}
	}
	if assign["state-a"] != ids["Handbuch/a.md"] || assign["old-b"] != ids["b.md"] {
		t.Errorf("assign: %v", assign)
	}
	if id, ok := assign["old-a"]; ok && id != "" {
		t.Errorf("a state of an earlier item got %s", id)
	}
	if _, ok := assign["state-orphan"]; ok {
		t.Error("an orphaned state got an id")
	}
	if assign["free-2"] != LegacyID("/docs", "free.md") || !isUUID(assign["free-1"]) || !r.Exists(assign["free-1"]) || !r.Exists(assign["free-2"]) {
		t.Errorf("free path: %v", assign)
	}
	// a file at the free path later gets the newest deleted id back
	if got := r.Reconcile(append(tree, Entry{Path: "free.md", Type: TypeDocument})); got["free.md"] != assign["free-2"] {
		t.Errorf("restored free.md: %s", got["free.md"])
	}

	// the path history
	if got := r.MovedFrom("guide/a.md"); !slices.Equal(got, []string{ids["Handbuch/a.md"]}) {
		t.Errorf("guide/a.md: %v", got)
	}
	if got := r.MovedFrom("x.png"); !slices.Equal(got, []string{ids["z.png"]}) {
		t.Errorf("x.png: %v", got)
	}
	if got := r.MovedFrom("gone.md"); len(got) != 0 {
		t.Errorf("gone.md: %v", got)
	}
	if _, err = os.Stat(filepath.Join(dir, RedirectsMigrated)); err != nil {
		t.Errorf("redirects.json was not kept: %v", err)
	}
}

func TestSeedCollisionAndRebuild(t *testing.T) {
	c := &clock{time.Unix(1000, 0)}
	dir := t.TempDir()
	r := openTest(t, dir, c)
	// a collision: impossible to construct with xxhash, so the rebuild hints make one
	tree := entries("a.md", TypeDocument, "b.md", TypeDocument, "c.png", TypeResource)
	assign, err := r.Seed(tree, Hints{
		DocsRoot: "/docs",
		Rebuild:  true,
		ActiveStates: []StateHint{
			{UUID: "s-a", Path: "a.md", ItemID: "11111111-1111-4111-8111-111111111111"},
			// claims the legacy id of a.md... no: b.md claims the same item id as a.md
			{UUID: "s-b", Path: "b.md", ItemID: "11111111-1111-4111-8111-111111111111"},
		},
		Reservations: []ReservationHint{{Path: "c.png", ItemID: "22222222-2222-4222-8222-222222222222"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ids := r.Reconcile(tree)
	if ids["a.md"] != "11111111-1111-4111-8111-111111111111" || ids["c.png"] != "22222222-2222-4222-8222-222222222222" {
		t.Errorf("rebuild ids: %v", ids)
	}
	if ids["b.md"] != LegacyID("/docs", "b.md") || assign["s-b"] != ids["b.md"] {
		t.Errorf("the duplicate: %s, assign %v", ids["b.md"], assign)
	}

	// a legacy id taken: the second item by path gets a UUID
	r2 := openTest(t, t.TempDir(), c)
	legacyB := LegacyID("/docs", "b.md")
	if _, err = r2.Seed(entries("a.md", TypeDocument, "b.md", TypeDocument), Hints{DocsRoot: "/docs", Rebuild: true,
		ActiveStates: []StateHint{{UUID: "s", Path: "a.md", ItemID: legacyB}}}); err != nil {
		t.Fatal(err)
	}
	got := r2.Reconcile(entries("a.md", TypeDocument, "b.md", TypeDocument))
	if got["a.md"] != legacyB || !isUUID(got["b.md"]) {
		t.Errorf("collision: %v", got)
	}
}

// A failed write keeps the rows pending: they are written with the next change
func TestWriteFailureIsRetried(t *testing.T) {
	c := &clock{time.Unix(1000, 0)}
	dir := t.TempDir()
	r := openTest(t, dir, c)
	r.Reconcile(entries())
	db := r.db
	// break the database for one build
	broken, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "x.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	r.db = broken
	ids := r.Reconcile(entries("x.md", TypeDocument))
	r.db = db
	_ = broken.Close()
	if len(r.pending) == 0 {
		t.Fatal("nothing pending after the failed write")
	}
	r.Reconcile(entries("x.md", TypeDocument))
	if len(r.pending) != 0 {
		t.Fatal("the rows were not written again")
	}
	if err = r.Close(); err != nil {
		t.Fatal(err)
	}
	r = openTest(t, dir, c)
	if got := r.Reconcile(entries("x.md", TypeDocument)); got["x.md"] != ids["x.md"] {
		t.Error("the id was lost")
	}
}

// The applied flag of an op is written with the rows: a crash after a failed write finds neither,
// and the start applies the op that is on disk
func TestAppliedFlagCrashWindow(t *testing.T) {
	c := &clock{time.Unix(1000, 0)}
	dir := t.TempDir()
	r := openTest(t, dir, c)
	ids := r.Reconcile(entries("a.md", TypeDocument))
	if _, err := r.BeginMove(TypeDocument, "a.md", "b.md", ""); err != nil {
		t.Fatal(err)
	}
	db := r.db
	broken, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "x.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	r.db = broken
	r.Reconcile(entries("b.md", TypeDocument))
	_ = broken.Close()
	// the crash: nothing more is written
	_ = db.Close()

	r = openTest(t, dir, c)
	if got := r.Reconcile(entries("b.md", TypeDocument)); got["b.md"] != ids["a.md"] {
		t.Errorf("after the crash: %v, want the id %s", got, ids["a.md"])
	}
}

// An id is created once: BeginCreate refuses an id that is live, or deleted, so a create can
// neither move another item's row nor bring a tombstone back; a cancelled create tombstones only
// its own row
func TestCreateRefusesKnownIDs(t *testing.T) {
	c := &clock{time.Unix(1000, 0)}
	r := openTest(t, t.TempDir(), c)
	r.Reconcile(entries())
	id := NewID()
	op, err := r.BeginCreate(TypeResource, "a.png", id, OriginReservation, "acc")
	if err != nil {
		t.Fatal(err)
	}
	// a second create of the id while the first runs
	if _, err := r.BeginCreate(TypeResource, "z.png", id, OriginReservation, "acc"); !errors.Is(err, ErrIDExists) {
		t.Errorf("an id of a running create: %v", err)
	}
	if err = r.Finish(op); err != nil {
		t.Fatal(err)
	}
	r.Reconcile(entries("a.png", TypeResource))
	if _, err = r.BeginCreate(TypeResource, "b.png", id, OriginReservation, "acc"); !errors.Is(err, ErrIDExists) {
		t.Errorf("a live id: %v", err)
	}
	if p, _, ok := r.Path(id); !ok || p != "a.png" {
		t.Errorf("the live row moved: %q %v", p, ok)
	}
	del, _ := r.BeginDelete(TypeResource, "a.png")
	if err = r.Finish(del); err != nil {
		t.Fatal(err)
	}
	if _, err = r.BeginCreate(TypeResource, "c.png", id, OriginReservation, "acc"); !errors.Is(err, ErrIDExists) {
		t.Errorf("a deleted id: %v", err)
	}
	if item, ok, err := r.Item(id); err != nil || !ok || item.State != StateDeleted || item.Path != "a.png" {
		t.Errorf("the tombstone: %+v %v", item, ok)
	}

	// a cancelled create of a new id leaves a tombstone of that id only
	fresh := NewID()
	op, _ = r.BeginCreate(TypeResource, "d.png", fresh, OriginServer, "")
	if err = r.Apply(op); err != nil {
		t.Fatal(err)
	}
	r.Cancel(op)
	if item, ok, err := r.Item(fresh); err != nil || !ok || item.State != StateDeleted {
		t.Errorf("the cancelled create: %+v %v", item, ok)
	}
}
