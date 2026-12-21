package api

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/itemids"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/reservations"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
)

// The reservationId is the id of the item a registration creates: a folder, a page (also at
// -2) and a file (from the registration on). A registration that joins an item answers its id:
// a merged folder, the same file, a replace whose base matches. A replace that keeps both is a
// new file with the reservationId.
func TestReservationIDsAreItemIDs(t *testing.T) {
	e := newSyncEnv(t)

	folder := newReservationID(t)
	if r := e.register("bob", folderItem(folder, "neu"))[0]; r.State != reservations.StateDone || r.ID != folder || e.docID("neu") != folder {
		t.Fatalf("new folder: %+v", r.Result)
	}
	merged := newReservationID(t)
	if r := e.register("bob", folderItem(merged, "guide"))[0]; r.State != reservations.StateDone || r.ID != e.docID("guide") || r.ID == merged {
		t.Errorf("merged folder: %+v", r.Result)
	}

	page := newReservationID(t)
	b := newTestClient(t, e, "bob")
	if r := e.register("bob", pageItem(page, "guide/setup.md", newClientPage(t, b.actorID, "# Zweite\n")))[0]; r.State != reservations.StateDone ||
		r.Path != "guide/setup-2.md" || r.ID != page || e.docID("guide/setup-2.md") != page {
		t.Errorf("page at -2: %+v", r.Result)
	}

	data := []byte("a new picture")
	file := newReservationID(t)
	if r := e.register("bob", fileItem(file, "neu/a.png", data))[0]; r.State != reservations.StateRegistered || r.ID != file {
		t.Fatalf("file: %+v", r.Result)
	}
	if rec := e.do(http.MethodGet, "/resource/"+file+"/", "carol"); rec.Code != http.StatusNotFound {
		t.Errorf("a pending file by its id: %d", rec.Code)
	}
	if r := e.reservation("bob", file); r == nil || r.ID != file {
		t.Errorf("listed: %+v", r)
	}
	if rec, _ := e.putContent("bob", file, "", data); rec.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
	if res := e.tm.ResourceAt("neu/a.png"); res == nil || res.ID != file {
		t.Fatalf("the uploaded file: %+v", res)
	}
	same := newReservationID(t)
	if r := e.register("alice", fileItem(same, "neu/a.png", data))[0]; r.State != reservations.StateDone || r.ID != file {
		t.Errorf("the same file: %+v", r.Result)
	}

	original := []byte(e.readFile("guide/image.png"))
	image := e.docID("guide/image.png")
	replace := newReservationID(t)
	if r := e.register("bob", replaceItem(replace, "guide/image.png", []byte("v2"), original))[0]; r.ID != image {
		t.Errorf("replace: %+v", r.Result)
	}
	keep := newReservationID(t)
	if r := e.register("bob", replaceItem(keep, "guide/image.png", []byte("v3"), []byte("not the base")))[0]; r.KeptBoth == nil ||
		r.ID != keep || r.KeptBoth.ID != image {
		t.Errorf("kept both: %+v", r.Result)
	}
}

// A reservationId that is or was an item id is rejected with id-exists, unless the item is the
// reservation's own; another account's reservation is foreign-reservation, also when that one is
// done; a pruned reservation's item counts as someone else's
func TestReservationIDExists(t *testing.T) {
	e := newSyncEnv(t)
	create := func(name string) string {
		rec := e.doBody(http.MethodPost, "/document/", "alice", `{"parent":"root","name":"`+name+`"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("create: %d", rec.Code)
		}
		var d wiki.Document
		if err := json.Unmarshal(rec.bytes(), &d); err != nil {
			t.Fatal(err)
		}
		return d.ID
	}
	if r := e.register("bob", folderItem(create("eins"), "x"))[0]; r.State != reservations.StateRejected || r.Reason != reservations.ReasonIDExists {
		t.Errorf("folder with a live id: %+v", r.Result)
	}
	if r := e.register("bob", fileItem(create("zwei"), "x.png", []byte("x")))[0]; r.State != reservations.StateRejected || r.Reason != reservations.ReasonIDExists {
		t.Errorf("file with a live id: %+v", r.Result)
	}
	deleted := create("drei")
	if rec := e.doBody(http.MethodDelete, "/document/"+deleted+"/", "alice", ""); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d", rec.Code)
	}
	b := newTestClient(t, e, "bob")
	if r := e.register("bob", pageItem(deleted, "y.md", newClientPage(t, b.actorID, "# Y\n")))[0]; r.State != reservations.StateRejected ||
		r.Reason != reservations.ReasonIDExists {
		t.Errorf("page with a deleted id: %+v", r.Result)
	}

	folder := newReservationID(t)
	if r := e.register("bob", folderItem(folder, "bobs"))[0]; r.State != reservations.StateDone {
		t.Fatalf("folder: %+v", r.Result)
	}
	if r := e.register("alice", folderItem(folder, "alices"))[0]; r.Reason != reservations.ReasonForeignReservation {
		t.Errorf("another account's reservation: %+v", r.Result)
	}
	if r := e.register("bob", folderItem(folder, "bobs"))[0]; r.State != reservations.StateDone || r.ID != folder {
		t.Errorf("repeated: %+v", r.Result)
	}

	// the reservation is pruned: its folder is no longer bob's to register again
	e.stop()
	e.execReservations("DELETE FROM reservations WHERE reservation_id = ?", folder)
	e.start()
	if r := e.register("bob", folderItem(folder, "bobs"))[0]; r.Reason != reservations.ReasonIDExists {
		t.Errorf("after the prune: %+v", r.Result)
	}
}

// A file whose completion crashed after it was written, before the reservation was stored, is
// done with its own id when the last chunk comes again
func TestReservationCompletionRetry(t *testing.T) {
	e := newSyncEnv(t)
	data := []byte("crash picture")
	id := newReservationID(t)
	if r := e.register("bob", fileItem(id, "crash.png", data))[0]; r.State != reservations.StateRegistered {
		t.Fatalf("register: %+v", r.Result)
	}
	abs := filepath.Join(e.project, "docs", "crash.png")
	e.tm.LockFS()
	err := e.tm.WriteNewItem(wiki.TypeResource, "crash.png", id, itemids.OriginReservation, e.authn.UserByUsername("bob").ID,
		func() error { return os.WriteFile(abs, data, 0o644) })
	e.tm.UnlockFS()
	if err != nil {
		t.Fatal(err)
	}
	e.tm.CreateItemTree()
	if r := e.register("bob", fileItem(id, "crash.png", data))[0]; r.State != reservations.StateRegistered || r.ID != id {
		t.Errorf("registered again: %+v", r.Result)
	}
	if rec, _ := e.putContent("bob", id, "", data); rec.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
	if r := e.reservation("bob", id); r == nil || r.State != reservations.StateDone || r.ID != id || e.docID("crash.png") != id {
		t.Errorf("done: %+v", r)
	}
	if e.exists("crash-2.png") {
		t.Error("the file was written twice")
	}
}

// A file that was pending when the backend got the item ids keeps the id it was announced with,
// the hash of its path
func TestReservationItemIDBackfill(t *testing.T) {
	e := newSyncEnv(t)
	data := []byte("old picture")
	id := newReservationID(t)
	if r := e.register("bob", fileItem(id, "alt.png", data))[0]; r.State != reservations.StateRegistered {
		t.Fatalf("register: %+v", r.Result)
	}
	e.stop()
	e.execReservations("UPDATE reservations SET item_id = '' WHERE reservation_id = ?", id)
	e.start()
	legacy := itemids.LegacyID(e.tm.RootPath(), "alt.png")
	if r := e.reservation("bob", id); r == nil || r.ID != legacy {
		t.Fatalf("after the upgrade: %+v", r)
	}
	if rec, _ := e.putContent("bob", id, "", data); rec.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
	if got := e.docID("alt.png"); got != legacy {
		t.Errorf("the file has the id %s, want %s", got, legacy)
	}
}

// execReservations runs a statement on the reservations database of a stopped server
func (e *syncEnv) execReservations(query string, args ...any) {
	e.t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(e.stateDir, reservations.DatabaseFileName))
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err = db.Exec(query, args...); err != nil {
		e.t.Fatal(err)
	}
}
