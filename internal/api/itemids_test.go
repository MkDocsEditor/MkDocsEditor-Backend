package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/collab"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/itemids"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/metrics"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// sidecars returns the metas of the active Automerge states, by path
func (e *syncEnv) sidecars() map[string]collab.DocumentMeta {
	e.t.Helper()
	out := map[string]collab.DocumentMeta{}
	dir := filepath.Join(e.stateDir, "documents")
	entries, err := os.ReadDir(dir)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, f := range entries {
		if f.IsDir() || !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, f.Name()))
		if err != nil {
			e.t.Fatal(err)
		}
		var meta collab.DocumentMeta
		if err = json.Unmarshal(data, &meta); err != nil {
			e.t.Fatal(err)
		}
		out[meta.Path] = meta
	}
	return out
}

// toPreRegistry turns the state directory into one of the backend before the item registry:
// no items.db, no marker, sidecars without itemId
func (e *syncEnv) toPreRegistry() {
	e.t.Helper()
	for _, name := range []string{itemids.DatabaseFileName, itemids.DatabaseFileName + "-wal", itemids.DatabaseFileName + "-shm", itemids.MigratedMarker} {
		if err := os.Remove(filepath.Join(e.stateDir, name)); err != nil && !os.IsNotExist(err) {
			e.t.Fatal(err)
		}
	}
	for _, dir := range []string{filepath.Join(e.stateDir, "documents"), filepath.Join(e.stateDir, "documents", "deleted")} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			e.t.Fatal(err)
		}
		for _, f := range entries {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".json") {
				continue
			}
			p := filepath.Join(dir, f.Name())
			data, err := os.ReadFile(p)
			if err != nil {
				e.t.Fatal(err)
			}
			var m map[string]any
			if err = json.Unmarshal(data, &m); err != nil {
				e.t.Fatal(err)
			}
			delete(m, "itemId")
			data, _ = json.Marshal(m)
			if err = os.WriteFile(p, data, 0o600); err != nil {
				e.t.Fatal(err)
			}
		}
	}
}

// The first start of the new backend keeps every id of today, turns redirects.json into the
// path history and gives every state its item id; an old id of an item moved before the upgrade
// answers 404
func TestItemIDMigration(t *testing.T) {
	e := newSyncEnv(t)
	e.withLinks()
	a := newTestClient(t, e, "alice")
	a.connect(e.docID("guide/setup.md"))
	a.appendText("Text.\n")
	eventually(t, "file", func() bool { return strings.HasSuffix(e.readFile("guide/setup.md"), "Text.\n") })
	a.disconnect()
	epoch := a.epoch
	e.stop()

	// what the old backend left: guide/old.png was moved to guide/image.png, a page was deleted
	e.toPreRegistry()
	root := filepath.Join(e.project, "docs")
	redirects := []map[string]any{
		{"time": time.Unix(100, 0), "type": "resource", "oldPath": "guide/old.png", "newPath": "guide/image.png"},
		{"time": time.Unix(101, 0), "type": "document", "oldPath": "gone.md", "newPath": "deleted-since.md"},
	}
	data, _ := json.Marshal(redirects)
	if err := os.WriteFile(filepath.Join(e.stateDir, "redirects.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	e.start()

	for _, p := range []string{"index.md", "guide", "guide/setup.md", "guide/image.png"} {
		if got := e.docID(p); got != itemids.LegacyID(root, p) {
			t.Errorf("%s: %s, want the id of today", p, got)
		}
	}
	if e.docID("") != wiki.RootSectionID {
		t.Error("the root is not root")
	}
	if meta := e.sidecars()["guide/setup.md"]; meta.ItemID != e.docID("guide/setup.md") {
		t.Errorf("sidecar: %+v", meta)
	}
	if _, err := os.Stat(filepath.Join(e.stateDir, "redirects.json.migrated")); err != nil {
		t.Errorf("redirects.json was not kept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(e.stateDir, itemids.MigratedMarker)); err != nil {
		t.Errorf("no marker: %v", err)
	}
	// the client keeps its copy: same id, same epoch
	a.connect(e.docID("guide/setup.md"))
	if a.epoch != epoch {
		t.Error("the migration started a new epoch")
	}
	// an old id of the moved file is unknown, its old path is in the path history
	oldID := itemids.LegacyID(root, "guide/old.png")
	if rec := e.do(http.MethodGet, "/resource/"+oldID+"/", "carol"); rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "movedTo") {
		t.Errorf("old id: %d %s", rec.Code, rec.Body.String())
	}
	b := newTestClient(t, e, "bob")
	b.connect(e.docID("index.md"))
	b.appendText("![Bild](guide/old.png)\n")
	b.waitFor("the late fix", func() bool { return strings.HasSuffix(b.textLocked(), "![Bild](guide/image.png)\n") })

	// the next start is no migration
	e.restart()
	if got := e.docID("guide/setup.md"); got != itemids.LegacyID(root, "guide/setup.md") {
		t.Errorf("after the restart: %s", got)
	}
}

// New items get UUIDs; a page deleted and created again through the API is a new item with a
// new lineage, a file that comes back on disk gets its id and its lineage back
func TestItemIDsOfNewAndDeletedItems(t *testing.T) {
	e := newSyncEnv(t)
	rec := e.doBody(http.MethodPost, "/document/", "alice", `{"parent":"root","name":"neu"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var d wiki.Document
	if err := json.Unmarshal(rec.bytes(), &d); err != nil {
		t.Fatal(err)
	}
	if u, err := uuid.Parse(d.ID); err != nil || u.String() != d.ID || u.Version() != 4 {
		t.Fatalf("the new page has the id %q", d.ID)
	}
	a := newTestClient(t, e, "alice")
	a.connect(d.ID)
	a.appendText("first\n")
	eventually(t, "file", func() bool { return strings.HasSuffix(e.readFile("neu.md"), "first\n") })
	a.disconnect()
	first := a.epoch

	// force: the disconnect above may not have reached the session yet
	if rec = e.doBody(http.MethodDelete, "/document/"+d.ID+"/?force=true", "alice", ""); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d", rec.Code)
	}
	if rec = e.doBody(http.MethodPost, "/document/", "alice", `{"parent":"root","name":"neu"}`); rec.Code != http.StatusOK {
		t.Fatalf("create again: %d", rec.Code)
	}
	again := e.docID("neu.md")
	if again == d.ID {
		t.Fatal("a deleted id came back for a creation through the API")
	}
	c := newTestClient(t, e, "bob")
	c.connect(again)
	if c.epoch == first || strings.Contains(c.text(), "first") {
		t.Errorf("the new page took the old lineage: %q", c.text())
	}
	c.disconnect()
	if rec = e.do(http.MethodGet, "/document/"+d.ID+"/", "carol"); rec.Code != http.StatusNotFound {
		t.Errorf("the deleted id: %d", rec.Code)
	}

	// deleted again, and the first file comes back on disk (a git revert): the old id and lineage
	if rec = e.doBody(http.MethodDelete, "/document/"+again+"/?force=true", "alice", ""); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d", rec.Code)
	}
	e.writeFile("neu.md", "first\n")
	e.tm.CreateItemTree()
	if got := e.docID("neu.md"); got != again {
		t.Fatalf("restored page: %s, want the newest deleted id %s", got, again)
	}
}

// A tree build between the rename of a move and the registry update keeps the ids
func TestItemIDsBuildDuringMove(t *testing.T) {
	e := newSyncEnv(t)
	e.withLinks()
	guide, setup := e.docID("guide"), e.docID("guide/setup.md")
	builds := 0
	e.ss.SetAfterMoveRename(func() {
		builds++
		e.tm.CreateItemTree()
	})
	e.postMove("alice", collab.MoveRequest{Type: wiki.TypeSection, ID: guide, Parent: wiki.RootSectionID, Name: "Handbuch"})
	if builds != 1 {
		t.Fatalf("%d builds in the move", builds)
	}
	if e.docID("Handbuch") != guide || e.docID("Handbuch/setup.md") != setup {
		t.Error("the build during the move changed ids")
	}
	e.ss.SetAfterMoveRename(nil)
	e.restart()
	if e.docID("Handbuch/setup.md") != setup {
		t.Error("the id changed with the restart")
	}
}

// A tree build between the disk change of a create or delete and its registry update keeps the
// id of the server: an API create, a delete, a file completion and an adoption get no external id
func TestItemIDsBuildDuringWrites(t *testing.T) {
	e := newSyncEnv(t)
	builds := 0
	e.tm.SetAfterDiskChange(func() {
		builds++
		e.tm.CreateItemTree()
	})
	notExternal := func(what string, id string) {
		t.Helper()
		if origin, _, ok := e.tm.Registry().Origin(id); !ok || origin == itemids.OriginExternal {
			t.Errorf("%s: origin %q %v", what, origin, ok)
		}
	}

	rec := e.doBody(http.MethodPost, "/document/", "alice", `{"parent":"root","name":"neu"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d", rec.Code)
	}
	var d wiki.Document
	if err := json.Unmarshal(rec.bytes(), &d); err != nil {
		t.Fatal(err)
	}
	if e.docID("neu.md") != d.ID {
		t.Errorf("created: %s, answered %s", e.docID("neu.md"), d.ID)
	}
	notExternal("create", d.ID)

	if rec = e.doBody(http.MethodDelete, "/document/"+d.ID+"/", "alice", ""); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d", rec.Code)
	}
	if e.tm.Registry().Exists(d.ID) == false {
		t.Error("the deleted id has no tombstone")
	}
	if _, _, ok := e.tm.Registry().Path(d.ID); ok {
		t.Error("the deleted id is live")
	}

	data := []byte("upload")
	resID := newReservationID(t)
	e.register("bob", fileItem(resID, "upload.png", data))
	if rec, _ := e.putContent("bob", resID, "", data); rec.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
	notExternal("completion", e.docID("upload.png"))

	b := newTestClient(t, e, "bob")
	page := e.register("bob", pageItem(newReservationID(t), "offline.md", newClientPage(t, b.actorID, "# Offline\n")))[0]
	if page.State != "done" {
		t.Fatalf("adoption: %+v", page.Result)
	}
	notExternal("adoption", page.ID)
	if builds < 4 {
		t.Errorf("only %d builds ran during the writes", builds)
	}
}

// A missing row does not hold its path: an API move and a folder registration into it succeed
// and the missing row becomes a tombstone
func TestItemIDsMissingRowGivesWay(t *testing.T) {
	e := newSyncEnv(t)
	image := e.docID("guide/image.png")
	if err := os.Remove(filepath.Join(e.project, "docs", "guide", "image.png")); err != nil {
		t.Fatal(err)
	}
	e.tm.CreateItemTree()
	e.writeFile("other.png", "other")
	e.tm.CreateItemTree()
	other := e.docID("other.png")
	e.postMove("alice", collab.MoveRequest{Type: wiki.TypeResource, ID: other, Parent: e.docID("guide"), Name: "image.png"})
	if e.docID("guide/image.png") != other {
		t.Error("the moved file does not have its id")
	}
	if _, _, ok := e.tm.Registry().Path(image); ok || !e.tm.Registry().Exists(image) {
		t.Error("the missing row is not a tombstone")
	}

	if err := os.Mkdir(filepath.Join(e.project, "docs", "fotos"), 0o755); err != nil {
		t.Fatal(err)
	}
	e.tm.CreateItemTree()
	fotos := e.docID("fotos")
	if err := os.Remove(filepath.Join(e.project, "docs", "fotos")); err != nil {
		t.Fatal(err)
	}
	e.tm.CreateItemTree()
	r := e.register("bob", folderItem(newReservationID(t), "fotos"))[0]
	if r.State != "done" || e.docID("fotos") == fotos {
		t.Errorf("folder registration: %+v", r.Result)
	}
	if _, _, ok := e.tm.Registry().Path(fotos); ok || !e.tm.Registry().Exists(fotos) {
		t.Error("the missing folder row is not a tombstone")
	}
}

// openSession archives an active state that belongs to another item: the page starts a new
// lineage with the text of its file
func TestItemIDsMismatchedStateIsArchived(t *testing.T) {
	e := newSyncEnv(t)
	a := newTestClient(t, e, "alice")
	id := e.docID("guide/setup.md")
	a.connect(id)
	a.appendText("Text.\n")
	eventually(t, "file", func() bool { return strings.HasSuffix(e.readFile("guide/setup.md"), "Text.\n") })
	a.disconnect()
	epoch := a.epoch
	e.stop()
	e.setSidecarItemID("guide/setup.md", "another-item")
	e.start()
	a.connect(id)
	if a.epoch == epoch {
		t.Error("the state of another item was used")
	}
	if !strings.HasSuffix(a.text(), "Text.\n") {
		t.Errorf("text %q", a.text())
	}
	if meta, ok := e.sidecars()["guide/setup.md"]; !ok || meta.ItemID != id {
		t.Errorf("the new state: %+v", meta)
	}
}

// setSidecarItemID rewrites the item id in the sidecar of the active state at a path
func (e *syncEnv) setSidecarItemID(rel string, itemID string) {
	e.t.Helper()
	files, err := filepath.Glob(filepath.Join(e.stateDir, "documents", "*.json"))
	if err != nil {
		e.t.Fatal(err)
	}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			e.t.Fatal(err)
		}
		var meta map[string]any
		if json.Unmarshal(data, &meta) != nil || meta["path"] != rel {
			continue
		}
		meta["itemId"] = itemID
		if data, err = json.Marshal(meta); err != nil {
			e.t.Fatal(err)
		}
		if err = os.WriteFile(f, data, 0o600); err != nil {
			e.t.Fatal(err)
		}
		return
	}
	e.t.Fatalf("no sidecar for %s", rel)
}

// A crash during the seed (before items.migrated) seeds again at the next start with the same
// ids and path history
func TestItemIDMigrationAfterACrash(t *testing.T) {
	e := newSyncEnv(t)
	e.stop()
	e.toPreRegistry()
	redirects := []map[string]any{{"time": time.Unix(100, 0), "type": "resource", "oldPath": "guide/old.png", "newPath": "guide/image.png"}}
	data, _ := json.Marshal(redirects)
	if err := os.WriteFile(filepath.Join(e.stateDir, "redirects.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	e.start()
	ids := map[string]string{}
	for _, rel := range []string{"guide", "guide/setup.md", "index.md", "guide/image.png"} {
		ids[rel] = e.docID(rel)
	}
	e.stop()
	// the crash: the registry is written, the marker is not
	if err := os.Remove(filepath.Join(e.stateDir, itemids.MigratedMarker)); err != nil {
		t.Fatal(err)
	}
	e.start()
	for rel, id := range ids {
		if got := e.docID(rel); got != id {
			t.Errorf("%s: %s, before %s", rel, got, id)
		}
	}
	if item, ok := e.ss.MovedFrom("guide/old.png"); !ok || item.Path != "guide/image.png" {
		t.Errorf("the path history: %+v %v", item, ok)
	}
}

// A crash between the rename of a move and the rest of it: the next start applies the move to
// the registry and moves the Automerge state to the page; a move that did not reach the disk is
// dropped
func TestItemIDsCrashDuringMove(t *testing.T) {
	e := newSyncEnv(t)
	a := newTestClient(t, e, "alice")
	id := e.docID("guide/setup.md")
	a.connect(id)
	a.appendText("Text.\n")
	eventually(t, "file", func() bool { return strings.HasSuffix(e.readFile("guide/setup.md"), "Text.\n") })
	a.disconnect()
	epoch := a.epoch
	indexID := e.docID("index.md")
	// a file on its way into a folder that moves
	resID := newReservationID(t)
	if r := e.register("bob", fileItem(resID, "fotos/x.png", []byte("x")))[0]; r.State != "registered" {
		t.Fatalf("register: %+v", r.Result)
	}
	fotos := e.docID("fotos")
	e.stop()

	// the moves announced and renamed, then the crash; another announced but not renamed
	registry, err := itemids.Open(e.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = registry.BeginMove(wiki.TypeDocument, "guide/setup.md", "setup.md", ""); err != nil {
		t.Fatal(err)
	}
	if _, err = registry.BeginMove(wiki.TypeDocument, "index.md", "start.md", ""); err != nil {
		t.Fatal(err)
	}
	if _, err = registry.BeginMove(wiki.TypeSection, "fotos", "bilder", ""); err != nil {
		t.Fatal(err)
	}
	if err = registry.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(filepath.Join(e.project, "docs", "guide", "setup.md"), filepath.Join(e.project, "docs", "setup.md")); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(filepath.Join(e.project, "docs", "fotos"), filepath.Join(e.project, "docs", "bilder")); err != nil {
		t.Fatal(err)
	}
	e.start()

	if e.docID("bilder") != fotos {
		t.Error("the moved folder lost its id")
	}
	if r := e.reservation("bob", resID); r == nil || r.Path != "bilder/x.png" {
		t.Errorf("the reservation did not follow its folder: %+v", r)
	}

	if e.docID("setup.md") != id || e.docID("index.md") != indexID {
		t.Fatal("the start lost ids")
	}
	if meta, ok := e.sidecars()["setup.md"]; !ok || meta.ItemID != id {
		t.Errorf("the state did not follow the page: %+v", e.sidecars())
	}
	a.connect(id)
	if a.epoch != epoch || !strings.HasSuffix(a.text(), "Text.\n") {
		t.Errorf("after the crash: epoch %s (was %s), text %q", a.epoch, epoch, a.text())
	}
}

// --rebuild-item-ids takes the ids of pages with a state from their sidecars, of the items of
// done reservations from the reservations, the others from their paths
func TestItemIDsRebuild(t *testing.T) {
	e := newSyncEnv(t)
	rec := e.doBody(http.MethodPost, "/document/", "alice", `{"parent":"root","name":"neu"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d", rec.Code)
	}
	page := e.docID("neu.md")
	a := newTestClient(t, e, "alice")
	a.connect(page)
	a.disconnect()
	if rec = e.doBody(http.MethodPost, "/section/", "alice", `{"parent":"root","name":"sammlung"}`); rec.Code != http.StatusOK {
		t.Fatalf("create section: %d", rec.Code)
	}
	index := e.docID("index.md")
	// a folder and a file of reservations
	folder, file := newReservationID(t), newReservationID(t)
	data := []byte("reserved")
	e.register("bob", folderItem(folder, "reserviert"), fileItem(file, "reserviert/x.png", data))
	if rec, _ := e.putContent("bob", file, "", data); rec.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
	e.stop()

	e.rebuildItemIDs = true
	e.start()
	if e.docID("neu.md") != page {
		t.Error("the page with a state lost its id")
	}
	if e.docID("index.md") != index {
		t.Error("an item that never moved lost its id")
	}
	if e.docID("reserviert") != folder || e.docID("reserviert/x.png") != file {
		t.Error("the items of reservations lost their ids")
	}
	// without a state: the id of its path, the loss the design accepts
	if got := e.docID("sammlung"); got != itemids.LegacyID(e.tm.RootPath(), "sammlung") {
		t.Errorf("sammlung: %s", got)
	}
}

// A move that fails after the rename is undone under the build lock: a build that starts during
// the undo waits, and no item gets an external id
func TestItemIDsFailedMoveUndo(t *testing.T) {
	e := newSyncEnv(t)
	config := filepath.Join(e.project, "mkdocs.yml")
	data, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(config, append(data, []byte("nav:\n  - Setup: guide/setup.md\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	guide, setup := e.docID("guide"), e.docID("guide/setup.md")
	external := testutil.ToFloat64(metrics.ItemIDsCreated.WithLabelValues(itemids.OriginExternal))

	built := make(chan struct{})
	e.ss.SetDuringMoveUndo(func() {
		go func() {
			e.tm.CreateItemTree()
			close(built)
		}()
		select {
		case <-built:
			t.Error("a build ran during the undo")
		case <-time.After(100 * time.Millisecond):
		}
	})
	// mkdocs.yml cannot be written: the move fails after the rename
	if err = os.Chmod(e.project, 0o555); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(e.project, 0o755) }()
	body, _ := json.Marshal(collab.MoveRequest{Type: wiki.TypeSection, ID: guide, Parent: wiki.RootSectionID, Name: "Handbuch"})
	rec := e.doBody(http.MethodPost, "/move/", "alice", string(body))
	if err = os.Chmod(e.project, 0o755); err != nil {
		t.Fatal(err)
	}
	if rec.Code == http.StatusOK {
		t.Fatal("the move did not fail")
	}
	<-built
	if e.docID("guide") != guide || e.docID("guide/setup.md") != setup || e.exists("Handbuch") {
		t.Error("the undo lost ids or files")
	}
	if got := testutil.ToFloat64(metrics.ItemIDsCreated.WithLabelValues(itemids.OriginExternal)); got != external {
		t.Errorf("%v external ids were created", got-external)
	}
}
