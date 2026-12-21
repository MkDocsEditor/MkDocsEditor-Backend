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
// done; after a prune the registry row decides: the item's own account joins it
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

	// the reservation is pruned: the registry row of its folder decides, bob's retry joins it
	e.stop()
	e.execReservations("DELETE FROM reservations WHERE reservation_id = ?", folder)
	e.start()
	if r := e.register("alice", folderItem(folder, "alices"))[0]; r.Reason != reservations.ReasonIDExists {
		t.Errorf("another account after the prune: %+v", r.Result)
	}
	// alice's rejection is stored under the id: it goes too
	e.stop()
	e.execReservations("DELETE FROM reservations WHERE reservation_id = ?", folder)
	e.start()
	if r := e.register("bob", folderItem(folder, "bobs"))[0]; r.State != reservations.StateDone || r.ID != folder || r.Path != "bobs" {
		t.Errorf("after the prune: %+v", r.Result)
	}
}

// A registration whose answer was lost is decided by the registry row of its id, not by the
// stored reservation: a live item a reservation of the account created is joined at its current
// path, a deleted one is id-exists
func TestReservationRetryByRegistryRow(t *testing.T) {
	e := newSyncEnv(t)
	bob := e.authn.UserByUsername("bob").ID
	prune := func(id string) {
		e.stop()
		e.execReservations("DELETE FROM reservations WHERE reservation_id = ?", id)
		e.start()
	}

	// a crash after the folder was made, before the registration was stored
	crashed := newReservationID(t)
	e.tm.LockFS()
	err := e.tm.WriteNewItem(wiki.TypeSection, "absturz", crashed, itemids.OriginReservation, bob,
		func() error { return os.Mkdir(filepath.Join(e.project, "docs", "absturz"), 0o755) })
	e.tm.UnlockFS()
	if err != nil {
		t.Fatal(err)
	}
	e.tm.CreateItemTree()
	if r := e.register("bob", folderItem(crashed, "absturz"))[0]; r.State != reservations.StateDone || r.ID != crashed || r.Path != "absturz" {
		t.Errorf("after the crash: %+v", r.Result)
	}
	if e.exists("absturz-2") {
		t.Error("the folder was made twice")
	}

	// the folder moved after the answer was lost
	moved := newReservationID(t)
	if r := e.register("bob", folderItem(moved, "vorher"))[0]; r.State != reservations.StateDone {
		t.Fatalf("folder: %+v", r.Result)
	}
	if rec := e.doBody(http.MethodPut, "/section/"+moved+"/", "alice", `{"name":"nachher"}`); rec.Code != http.StatusOK {
		t.Fatalf("rename: %d %s", rec.Code, rec.Body.String())
	}
	prune(moved)
	if r := e.register("bob", folderItem(moved, "vorher"))[0]; r.State != reservations.StateDone || r.ID != moved || r.Path != "nachher" ||
		!r.Renamed {
		t.Errorf("after the move: %+v", r.Result)
	}
	if e.exists("vorher") {
		t.Error("the folder was made again")
	}

	// the folder was deleted after the answer was lost
	deleted := newReservationID(t)
	if r := e.register("bob", folderItem(deleted, "weg"))[0]; r.State != reservations.StateDone {
		t.Fatalf("folder: %+v", r.Result)
	}
	if rec := e.do(http.MethodDelete, "/section/"+deleted+"/", "alice"); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d", rec.Code)
	}
	prune(deleted)
	if r := e.register("bob", folderItem(deleted, "weg"))[0]; r.State != reservations.StateRejected || r.Reason != reservations.ReasonIDExists {
		t.Errorf("after the delete: %+v", r.Result)
	}
	if e.exists("weg") {
		t.Error("the deleted folder came back")
	}

	// a file written before the crash, registered again without the stored reservation
	data := []byte("lost answer")
	file := newReservationID(t)
	e.tm.LockFS()
	err = e.tm.WriteNewItem(wiki.TypeResource, "verloren.png", file, itemids.OriginReservation, bob,
		func() error { return os.WriteFile(filepath.Join(e.project, "docs", "verloren.png"), data, 0o644) })
	e.tm.UnlockFS()
	if err != nil {
		t.Fatal(err)
	}
	e.tm.CreateItemTree()
	if r := e.register("bob", fileItem(file, "verloren.png", data))[0]; r.State != reservations.StateDone || r.ID != file {
		t.Errorf("file after the crash: %+v", r.Result)
	}
	if r := e.register("alice", fileItem(file, "verloren.png", data))[0]; r.Reason != reservations.ReasonForeignReservation {
		t.Errorf("file of another account: %+v", r.Result)
	}
}

// A page id that is no item id is invalid-document, and nothing is stored
func TestReservationDocumentIDFormat(t *testing.T) {
	e := newSyncEnv(t)
	b := newTestClient(t, e, "bob")
	for _, id := range []string{"nope", "12345678901234567890123", "-1"} {
		it := fileItem(newReservationID(t), "bild.png", []byte("x"))
		it.Documents = []reservations.DocumentLink{{ID: id, ActorID: b.actorID}}
		r := e.register("bob", it)[0]
		if r.State != reservations.StateRejected || r.Reason != reservations.ReasonInvalidDocument || r.Field != "documents[0].id" {
			t.Errorf("%s: %+v", id, r.Result)
		}
		if got := e.reservation("bob", it.ReservationID); got != nil {
			t.Errorf("%s was stored: %+v", id, got)
		}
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

// A file that was pending when the backend got the item ids gets its reservationId as its id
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
	if r := e.reservation("bob", id); r == nil || r.ID != id {
		t.Fatalf("after the upgrade: %+v", r)
	}
	if rec, _ := e.putContent("bob", id, "", data); rec.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
	if got := e.docID("alt.png"); got != id {
		t.Errorf("the file has the id %s, want %s", got, id)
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

// A retry that joins the file of its id only joins the same bytes: a new version under the id of
// an earlier, pruned registration is changed, and the file stays as it was
func TestReservationJoinComparesBytes(t *testing.T) {
	e := newSyncEnv(t)
	data := []byte("first version")
	id := newReservationID(t)
	if r := e.register("bob", fileItem(id, "photo.png", data))[0]; r.State != reservations.StateRegistered {
		t.Fatalf("register: %+v", r.Result)
	}
	if rec, _ := e.putContent("bob", id, "", data); rec.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
	e.stop()
	e.execReservations("DELETE FROM reservations WHERE reservation_id = ?", id)
	e.start()
	if r := e.register("bob", fileItem(id, "photo.png", []byte("second version")))[0]; r.State != reservations.StateRejected ||
		r.Reason != reservations.ReasonChanged || r.Path != "photo.png" {
		t.Errorf("other bytes: %+v", r.Result)
	}
	if got := e.readFile("photo.png"); got != string(data) {
		t.Errorf("the file changed: %q", got)
	}
	if r := e.reservation("bob", id); r != nil {
		t.Errorf("the changed answer was stored: %+v", r)
	}
	if r := e.register("bob", fileItem(id, "photo.png", data))[0]; r.State != reservations.StateDone || r.ID != id || r.Path != "photo.png" {
		t.Errorf("the same bytes: %+v", r.Result)
	}
}

// A replace that keeps both and whose completion crashed after the copy was written, before the
// reservation was stored, finds the copy again: no third file. A copy that moved since is found
// at its new path; a deleted copy rejects the completion with id-exists.
func TestReservationKeptBothCompletionRetry(t *testing.T) {
	for _, tc := range []string{"in place", "moved", "deleted"} {
		t.Run(tc, func(t *testing.T) {
			e := newSyncEnv(t)
			original := []byte(e.readFile("guide/image.png"))
			data := []byte("bob's version")
			id := newReservationID(t)
			if r := e.register("bob", replaceItem(id, "guide/image.png", data, original))[0]; r.State != reservations.StateRegistered {
				t.Fatalf("register: %+v", r.Result)
			}
			// someone else changes the file during the upload: the completion keeps both
			e.writeFile("guide/image.png", "alice's version")
			e.tm.CreateItemTree()
			// the copy of the crashed completion
			e.tm.LockFS()
			err := e.tm.WriteNewItem(wiki.TypeResource, "guide/image-2.png", id, itemids.OriginReservation,
				e.authn.UserByUsername("bob").ID,
				func() error {
					return os.WriteFile(filepath.Join(e.project, "docs", "guide", "image-2.png"), data, 0o644)
				})
			e.tm.UnlockFS()
			if err != nil {
				t.Fatal(err)
			}
			e.tm.CreateItemTree()
			want, state := "guide/image-2.png", reservations.StateDone
			switch tc {
			case "moved":
				rec := e.doBody(http.MethodPost, "/move/", "alice",
					`{"type":"resource","id":"`+id+`","parent":"`+wiki.RootSectionID+`","name":"x.png"}`)
				if rec.Code != http.StatusOK {
					t.Fatalf("move: %d %s", rec.Code, rec.Body.String())
				}
				want = "x.png"
			case "deleted":
				if rec := e.do(http.MethodDelete, "/resource/"+id+"/", "alice"); rec.Code != http.StatusOK {
					t.Fatalf("delete: %d", rec.Code)
				}
				state = reservations.StateRejected
			}
			rec, _ := e.putContent("bob", id, "", data)
			r := e.reservation("bob", id)
			switch state {
			case reservations.StateDone:
				if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
					t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
				}
				if r == nil || r.State != state || r.ID != id || r.Path != want {
					t.Errorf("done: %+v", r)
				}
			default:
				if rec.Code != http.StatusConflict {
					t.Errorf("upload of a deleted copy: %d %s", rec.Code, rec.Body.String())
				}
				if r == nil || r.State != state || r.Reason != reservations.ReasonIDExists {
					t.Errorf("rejected: %+v", r)
				}
			}
			if tc != "in place" && e.exists("guide/image-2.png") {
				t.Error("the copy was written again")
			}
			if e.exists("guide/image-3.png") {
				t.Error("the copy was written twice")
			}
			if got := e.readFile("guide/image.png"); got != "alice's version" {
				t.Errorf("alice's file: %q", got)
			}
		})
	}
}
