package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/collab"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/gitstore"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/reservations"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
)

// deleteIf sends DELETE /<type>/<id>/ with If-Match (none when ifMatch is empty)
func (e *syncEnv) deleteIf(user string, itemType string, id string, ifMatch string) *httpRecorder {
	e.t.Helper()
	req, _ := http.NewRequest(http.MethodDelete, e.http.URL+APIPrefix+"/"+itemType+"/"+id+"/", nil)
	req.Header.Set("Authorization", authHeader(e.t, e.authn, user, testPasswords[user]))
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	r := &httpRecorder{Code: resp.StatusCode}
	_, _ = r.Body.ReadFrom(resp.Body)
	return r
}

// recDetails returns the details of an error answer
func recDetails(t *testing.T, rec *httpRecorder) map[string]any {
	t.Helper()
	var er ErrorResult
	if err := json.Unmarshal(rec.bytes(), &er); err != nil {
		t.Fatalf("error answer %q: %v", rec.Body.String(), err)
	}
	return er.Details
}

// A conditional delete removes the file only when it is the version the client saw
func TestConditionalDelete(t *testing.T) {
	e := newSyncEnv(t)
	original, err := os.ReadFile(filepath.Join(e.project, "docs", "guide", "image.png"))
	if err != nil {
		t.Fatal(err)
	}
	id := e.docID("guide/image.png")
	ifMatch := `"sha256:` + sha256Hex(original) + `"`

	for _, bad := range []string{"sha256:" + sha256Hex(original), `"` + sha256Hex(original) + `"`, `"sha256:ABC"`, "*"} {
		if rec := e.deleteIf("bob", "resource", id, bad); rec.Code != http.StatusBadRequest {
			t.Errorf("If-Match %s = %d", bad, rec.Code)
		}
	}
	if rec := e.deleteIf("bob", "document", e.docID("index.md"), ifMatch); rec.Code != http.StatusBadRequest {
		t.Errorf("If-Match on a page = %d", rec.Code)
	}

	// changed meanwhile: 412 with the hash of the version there now
	changed := []byte("someone else's version")
	if err = os.WriteFile(filepath.Join(e.project, "docs", "guide", "image.png"), changed, 0o644); err != nil {
		t.Fatal(err)
	}
	rec := e.deleteIf("bob", "resource", id, ifMatch)
	if rec.Code != http.StatusPreconditionFailed || recDetails(t, rec)["sha256"] != sha256Hex(changed) {
		t.Fatalf("changed file = %d %s", rec.Code, rec.Body.String())
	}
	if !e.exists("guide/image.png") {
		t.Fatal("the changed file was deleted")
	}

	// moved meanwhile: 404 with movedTo, then the delete against the new id
	e.postMove("alice", collab.MoveRequest{Type: wiki.TypeResource, ID: id, Parent: wiki.RootSectionID})
	ifMatch = `"sha256:` + sha256Hex(changed) + `"`
	rec = e.deleteIf("bob", "resource", id, ifMatch)
	movedTo, _ := recDetails(t, rec)["movedTo"].(map[string]any)
	if rec.Code != http.StatusNotFound || movedTo == nil || movedTo["path"] != "image.png" {
		t.Fatalf("moved file = %d %s", rec.Code, rec.Body.String())
	}
	if rec = e.deleteIf("bob", "resource", movedTo["id"].(string), ifMatch); rec.Code != http.StatusOK {
		t.Fatalf("delete at the new id = %d %s", rec.Code, rec.Body.String())
	}
	if e.exists("image.png") {
		t.Error("the file is still there")
	}

	// already gone: 404 without movedTo
	rec = e.deleteIf("bob", "resource", e.docID("image.png"), ifMatch)
	if rec.Code != http.StatusNotFound || recDetails(t, rec)["movedTo"] != nil {
		t.Errorf("deleted file = %d %s", rec.Code, rec.Body.String())
	}
}

// replaceItem is the registration of a new version of a file the client knew with base
func replaceItem(id string, path string, data []byte, base []byte) reservations.Item {
	it := fileItem(id, path, data)
	it.Mode, it.Base = reservations.ModeReplace, &reservations.Base{SHA256: sha256Hex(base)}
	return it
}

// A replace of a file that still has the base version overwrites it at its path: same id,
// links unchanged, the commit "Replace ..."
func TestReplaceMatchingBase(t *testing.T) {
	e := newGitEnv(t, gitstore.CommitterOptions{AfterLeave: time.Hour})
	original := []byte(e.readFile("guide/image.png"))
	id := e.docID("guide/image.png")
	data := []byte("the new version")
	resID := newReservationID(t)
	res := e.register("bob", replaceItem(resID, "guide/image.png", data, original))[0]
	if res.State != reservations.StateRegistered || res.Path != "guide/image.png" || res.Renamed || res.KeptBoth != nil || res.Recreated ||
		res.ID != id {
		t.Fatalf("register: %+v", res.Result)
	}
	// the file is there: the path is not reserved, nothing else may land on it anyway
	existsAnswer(t, "a folder at the file", e.doBody(http.MethodPost, "/section/", "alice",
		`{"parent":"`+e.docID("guide")+`","name":"image.png"}`), "guide/image.png", false)
	if again := e.register("bob", replaceItem(resID, "guide/image.png", data, original))[0]; again.State != reservations.StateRegistered ||
		again.Path != "guide/image.png" {
		t.Errorf("repeated: %+v", again.Result)
	}
	e.upload("bob", resID, data)
	if got := e.readFile("guide/image.png"); got != string(data) {
		t.Errorf("file %q", got)
	}
	if e.tm.GetResource(id) == nil {
		t.Error("the id changed")
	}
	if got := e.commits()[0]; got != "Replace guide/image.png" {
		t.Errorf("commit %q", got)
	}

	// the new version is there already: done at once
	if r := e.register("bob", replaceItem(newReservationID(t), "guide/image.png", data, original))[0]; r.State != reservations.StateDone {
		t.Errorf("the same version: %+v", r.Result)
	}
	// a malformed replace is a malformed item
	for name, c := range map[string]struct {
		it    reservations.Item
		field string
	}{
		"without base": {func() reservations.Item {
			it := replaceItem(newReservationID(t), "guide/image.png", data, original)
			it.Base = nil
			return it
		}(), "base.sha256"},
		"bad base hash": {func() reservations.Item {
			it := replaceItem(newReservationID(t), "guide/image.png", data, original)
			it.Base.SHA256 = "ABC"
			return it
		}(), "base.sha256"},
		"base of a create": {func() reservations.Item {
			it := replaceItem(newReservationID(t), "guide/image.png", data, original)
			it.Mode = reservations.ModeCreate
			return it
		}(), "base"},
		"of a page": {reservations.Item{ReservationID: newReservationID(t), Type: wiki.TypeDocument, Path: "index.md", Mode: reservations.ModeReplace,
			Base: &reservations.Base{SHA256: sha256Hex(original)}}, "mode"},
		"with pages": {func() reservations.Item {
			it := replaceItem(newReservationID(t), "guide/image.png", data, original)
			it.Documents = []reservations.DocumentLink{{UUID: "x", ActorID: "aa01", Path: "index.md", Destination: "guide/image.png"}}
			return it
		}(), "documents"},
	} {
		if r := e.register("bob", c.it)[0]; r.State != reservations.StateRejected || r.Reason != reservations.ReasonInvalid || r.Field != c.field {
			t.Errorf("%s: %+v", name, r.Result)
		}
	}
}

// A replace of a file that someone changed meanwhile keeps both: the new version next to it,
// with the version that was there for the notice
func TestReplaceKeepsBoth(t *testing.T) {
	e := newGitEnv(t, gitstore.CommitterOptions{AfterLeave: time.Hour})
	original := []byte(e.readFile("guide/image.png"))
	changed := "alice's version"
	e.writeFile("guide/image.png", changed)
	e.tm.CreateItemTree()
	data := []byte("bob's version")
	resID := newReservationID(t)
	res := e.register("bob", replaceItem(resID, "guide/image.png", data, original))[0]
	kb := res.KeptBoth
	if res.State != reservations.StateRegistered || res.Path != "guide/image-2.png" || !res.Renamed || kb == nil ||
		kb.Path != "guide/image.png" || kb.SHA256 != sha256Hex([]byte(changed)) || kb.Size != int64(len(changed)) ||
		kb.ID != e.docID("guide/image.png") || kb.ChangedBy == nil {
		t.Fatalf("register: %+v %+v", res.Result, kb)
	}
	e.upload("bob", resID, data)
	if e.readFile("guide/image.png") != changed || e.readFile("guide/image-2.png") != string(data) {
		t.Error("the versions are not side by side")
	}
	if got := e.commits()[0]; got != "Upload guide/image-2.png" {
		t.Errorf("commit %q", got)
	}
	// a repeated registration answers done with the kept version
	if again := e.register("bob", replaceItem(resID, "guide/image.png", data, original))[0]; again.State != reservations.StateDone ||
		again.KeptBoth == nil || again.Path != "guide/image-2.png" {
		t.Errorf("repeated: %+v", again.Result)
	}

	// changed during the upload: keep both at completion
	resID = newReservationID(t)
	newer := []byte("bob's newest version")
	if r := e.register("bob", replaceItem(resID, "guide/image.png", newer, []byte(changed)))[0]; r.Path != "guide/image.png" || r.KeptBoth != nil {
		t.Fatalf("register: %+v", r.Result)
	}
	e.writeFile("guide/image.png", "carol's version")
	rec, _ := e.putContent("bob", resID, "", newer)
	var uploaded wiki.Resource
	if err := json.Unmarshal(rec.bytes(), &uploaded); err != nil || rec.Code != http.StatusCreated || uploaded.RelPath != "guide/image-3.png" {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
	if again := e.register("bob", replaceItem(resID, "guide/image.png", newer, []byte(changed)))[0]; again.KeptBoth == nil ||
		again.KeptBoth.SHA256 != sha256Hex([]byte("carol's version")) {
		t.Errorf("repeated after the upload: %+v", again.Result)
	}
}

// A replace follows a move of the file; a replace of a deleted file brings it back
func TestReplaceMovedAndDeleted(t *testing.T) {
	e := newSyncEnv(t)
	original := []byte(e.readFile("guide/image.png"))
	e.postMove("alice", collab.MoveRequest{Type: wiki.TypeResource, ID: e.docID("guide/image.png"), Parent: wiki.RootSectionID})
	data := []byte("the new version")
	resID := newReservationID(t)
	res := e.register("bob", replaceItem(resID, "guide/image.png", data, original))[0]
	if res.State != reservations.StateRegistered || res.Path != "image.png" || !res.Renamed || res.KeptBoth != nil || res.Recreated {
		t.Fatalf("moved before: %+v", res.Result)
	}
	e.upload("bob", resID, data)
	if e.readFile("image.png") != string(data) || e.exists("guide/image.png") {
		t.Error("the moved file was not replaced")
	}

	// moved during the upload
	resID = newReservationID(t)
	newer := []byte("newer")
	if r := e.register("bob", replaceItem(resID, "image.png", newer, data))[0]; r.Path != "image.png" {
		t.Fatalf("register: %+v", r.Result)
	}
	e.postMove("alice", collab.MoveRequest{Type: wiki.TypeResource, ID: e.docID("image.png"), Parent: e.docID("guide")})
	e.upload("bob", resID, newer)
	if e.readFile("guide/image.png") != string(newer) || e.exists("image.png") {
		t.Error("the file moved during the upload was not replaced")
	}

	// deleted before
	if rec := e.doBody(http.MethodDelete, "/resource/"+e.docID("guide/image.png")+"/", "alice", ""); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d", rec.Code)
	}
	resID = newReservationID(t)
	res = e.register("bob", replaceItem(resID, "guide/image.png", data, newer))[0]
	if res.State != reservations.StateRegistered || res.Path != "guide/image.png" || !res.Recreated || res.KeptBoth != nil {
		t.Fatalf("deleted before: %+v", res.Result)
	}
	// it holds the path now, like a new file
	existsAnswer(t, "a folder at the path", e.doBody(http.MethodPost, "/section/", "alice",
		`{"parent":"`+e.docID("guide")+`","name":"image.png"}`), "guide/image.png", true)
	e.upload("bob", resID, data)
	if e.readFile("guide/image.png") != string(data) {
		t.Error("the deleted file is not back")
	}

	// deleted during the upload
	resID = newReservationID(t)
	if r := e.register("bob", replaceItem(resID, "guide/image.png", newer, data))[0]; r.Recreated {
		t.Fatalf("register: %+v", r.Result)
	}
	if rec := e.doBody(http.MethodDelete, "/resource/"+e.docID("guide/image.png")+"/", "alice", ""); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d", rec.Code)
	}
	e.upload("bob", resID, newer)
	if e.readFile("guide/image.png") != string(newer) {
		t.Error("the file deleted during the upload is not back")
	}
	if again := e.register("bob", replaceItem(resID, "guide/image.png", newer, data))[0]; !again.Recreated || again.State != reservations.StateDone {
		t.Errorf("repeated: %+v", again.Result)
	}
}

// A replace brought back at completion does not land on a path another registration holds: a
// replace held no path, so someone may have registered a new file there meanwhile
func TestReplaceRecreatedOnReservedPath(t *testing.T) {
	e := newSyncEnv(t)
	original := []byte(e.readFile("guide/image.png"))
	bobs := []byte("bob's version")
	bobID := newReservationID(t)
	if r := e.register("bob", replaceItem(bobID, "guide/image.png", bobs, original))[0]; r.State != reservations.StateRegistered || r.Path != "guide/image.png" {
		t.Fatalf("bob: %+v", r.Result)
	}
	if rec := e.doBody(http.MethodDelete, "/resource/"+e.docID("guide/image.png")+"/", "alice", ""); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d", rec.Code)
	}
	alices := []byte("alice's new file")
	aliceID := newReservationID(t)
	if r := e.register("alice", fileItem(aliceID, "guide/image.png", alices))[0]; r.State != reservations.StateRegistered || r.Path != "guide/image.png" {
		t.Fatalf("alice: %+v", r.Result)
	}
	rec, _ := e.putContent("bob", bobID, "", bobs)
	var uploaded wiki.Resource
	if err := json.Unmarshal(rec.bytes(), &uploaded); err != nil || rec.Code != http.StatusCreated || uploaded.RelPath != "guide/image-2.png" {
		t.Fatalf("bob's upload: %d %s", rec.Code, rec.Body.String())
	}
	e.upload("alice", aliceID, alices)
	if e.readFile("guide/image.png") != string(alices) || e.readFile("guide/image-2.png") != string(bobs) {
		t.Error("alice did not get her path")
	}
	if r := e.reservation("alice", aliceID); r == nil || r.Path != "guide/image.png" {
		t.Errorf("alice's registration: %+v", r)
	}
}

// Two replaces of the same version: the second keeps both, unless it is the same new version
func TestReplaceConcurrent(t *testing.T) {
	e := newSyncEnv(t)
	original := []byte(e.readFile("guide/image.png"))
	bobs, alices := []byte("bob's version"), []byte("alice's version")
	bobID, aliceID := newReservationID(t), newReservationID(t)
	e.register("bob", replaceItem(bobID, "guide/image.png", bobs, original))
	e.register("alice", replaceItem(aliceID, "guide/image.png", alices, original))
	e.upload("bob", bobID, bobs)
	rec, _ := e.putContent("alice", aliceID, "", alices)
	var uploaded wiki.Resource
	if err := json.Unmarshal(rec.bytes(), &uploaded); err != nil || rec.Code != http.StatusCreated || uploaded.RelPath != "guide/image-2.png" {
		t.Fatalf("alice's upload: %d %s", rec.Code, rec.Body.String())
	}
	if e.readFile("guide/image.png") != string(bobs) || e.readFile("guide/image-2.png") != string(alices) {
		t.Error("the versions are not side by side")
	}

	// the same new version twice: the second is done without a second file
	same := []byte("the same new version")
	first, second := newReservationID(t), newReservationID(t)
	e.register("bob", replaceItem(first, "guide/image.png", same, bobs))
	e.register("alice", replaceItem(second, "guide/image.png", same, bobs))
	e.upload("bob", first, same)
	if rec, _ = e.putContent("alice", second, "", same); rec.Code != http.StatusCreated {
		t.Fatalf("the second upload: %d %s", rec.Code, rec.Body.String())
	}
	if e.readFile("guide/image.png") != string(same) || e.exists("guide/image-3.png") {
		t.Error("the same version was kept twice")
	}
	if r := e.reservation("alice", second); r == nil || r.State != reservations.StateDone || r.Path != "guide/image.png" {
		t.Errorf("the second registration: %+v", r)
	}
}

// A crash after the new version was written and before the completion was saved: the retry
// finds the new version at the path and commits it as a replace
func TestReplaceRetryAfterWrite(t *testing.T) {
	e := newGitEnv(t, gitstore.CommitterOptions{AfterLeave: time.Hour})
	original := []byte(e.readFile("guide/image.png"))
	data := []byte("the new version")
	resID := newReservationID(t)
	e.register("bob", replaceItem(resID, "guide/image.png", data, original))
	e.writeFile("guide/image.png", string(data))
	e.upload("bob", resID, data)
	if got := e.commits()[0]; got != "Replace guide/image.png" {
		t.Errorf("commit %q", got)
	}
}

// A file that cannot be read is no other version: the registration is answered internal and
// stores nothing, the completion fails and the bytes stay for the retry
func TestReplaceUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	e := newSyncEnv(t)
	file := filepath.Join(e.project, "docs", "guide", "image.png")
	original := []byte(e.readFile("guide/image.png"))
	data := []byte("the new version")
	if err := os.Chmod(file, 0); err != nil {
		t.Fatal(err)
	}
	resID := newReservationID(t)
	r := e.register("bob", replaceItem(resID, "guide/image.png", data, original))[0]
	if r.State != reservations.StateRejected || r.Reason != reservations.ReasonInternal || r.KeptBoth != nil {
		t.Errorf("register: %+v", r.Result)
	}
	if e.reservation("bob", resID) != nil {
		t.Error("the rejection was stored")
	}
	if err := os.Chmod(file, 0o644); err != nil {
		t.Fatal(err)
	}
	if r = e.register("bob", replaceItem(resID, "guide/image.png", data, original))[0]; r.State != reservations.StateRegistered || r.Path != "guide/image.png" {
		t.Fatalf("registered again: %+v", r.Result)
	}
	if err := os.Chmod(file, 0); err != nil {
		t.Fatal(err)
	}
	if rec, _ := e.putContent("bob", resID, "", data); rec.Code != http.StatusInternalServerError {
		t.Errorf("upload of an unreadable file: %d %s", rec.Code, rec.Body.String())
	}
	if err := os.Chmod(file, 0o644); err != nil {
		t.Fatal(err)
	}
	if rec, _ := e.putContent("bob", resID, "", data); rec.Code != http.StatusCreated {
		t.Fatalf("retry: %d %s", rec.Code, rec.Body.String())
	}
	if e.readFile("guide/image.png") != string(data) || e.exists("guide/image-2.png") {
		t.Error("the retry did not replace the file")
	}
}

// The folder of the file is deleted during a replace: the new version brings both back
func TestReplaceFolderDeleted(t *testing.T) {
	e := newSyncEnv(t)
	if err := os.Mkdir(filepath.Join(e.project, "docs", "bilder"), 0o755); err != nil {
		t.Fatal(err)
	}
	e.writeFile("bilder/bild.png", "the old version")
	e.tm.CreateItemTree()
	data := []byte("the new version")
	resID := newReservationID(t)
	if r := e.register("bob", replaceItem(resID, "bilder/bild.png", data, []byte("the old version")))[0]; r.Path != "bilder/bild.png" || r.Recreated {
		t.Fatalf("register: %+v", r.Result)
	}
	if err := os.RemoveAll(filepath.Join(e.project, "docs", "bilder")); err != nil {
		t.Fatal(err)
	}
	e.tm.CreateItemTree()
	e.upload("bob", resID, data)
	if e.readFile("bilder/bild.png") != string(data) || e.tm.GetResource(e.docID("bilder/bild.png")) == nil {
		t.Error("the file is not back")
	}
	if again := e.register("bob", replaceItem(resID, "bilder/bild.png", data, []byte("the old version")))[0]; !again.Recreated {
		t.Errorf("repeated: %+v", again.Result)
	}
}

// Another editor with the file may cancel a pending replace of another account
func TestReplaceCancelWithFile(t *testing.T) {
	e := newSyncEnv(t)
	original := []byte(e.readFile("guide/image.png"))
	data := []byte("alice's new version")
	id := newReservationID(t)
	e.register("alice", replaceItem(id, "guide/image.png", data, original))
	if code := e.doBody(http.MethodDelete, "/reservations/"+id+"/?sha256="+sha256Hex(data), "bob", "").Code; code != http.StatusNoContent {
		t.Fatalf("cancel = %d", code)
	}
	if r := e.reservation("alice", id); r == nil || r.State != reservations.StateCancelled {
		t.Errorf("after: %+v", r)
	}
	if e.readFile("guide/image.png") != string(original) {
		t.Error("the file changed")
	}
}

// The file was moved and another file is at its old path now: the replace follows the move when
// the moved file has the base version
func TestReplaceFollowsRedirect(t *testing.T) {
	e := newSyncEnv(t)
	original := []byte(e.readFile("guide/image.png"))
	e.postMove("alice", collab.MoveRequest{Type: wiki.TypeResource, ID: e.docID("guide/image.png"), Parent: wiki.RootSectionID})
	e.writeFile("guide/image.png", "another file")
	e.tm.CreateItemTree()
	data := []byte("the new version")
	resID := newReservationID(t)
	res := e.register("bob", replaceItem(resID, "guide/image.png", data, original))[0]
	if res.State != reservations.StateRegistered || res.Path != "image.png" || res.KeptBoth != nil {
		t.Fatalf("register: %+v", res.Result)
	}
	e.upload("bob", resID, data)
	if e.readFile("image.png") != string(data) || e.readFile("guide/image.png") != "another file" {
		t.Error("the moved file was not the one replaced")
	}
}

// Neither the file at the path nor the one it was moved to has the base: the new version is kept
// next to the moved file, the one at the path is another file. An unreadable file at the path
// does not stop the replace when the moved file has the base.
func TestReplaceRedirectKeepsBoth(t *testing.T) {
	e := newSyncEnv(t)
	original := []byte(e.readFile("guide/image.png"))
	e.postMove("alice", collab.MoveRequest{Type: wiki.TypeResource, ID: e.docID("guide/image.png"), Parent: wiki.RootSectionID})
	e.writeFile("image.png", "alice's version")
	e.writeFile("guide/image.png", "another file")
	e.tm.CreateItemTree()
	data := []byte("bob's version")
	res := e.register("bob", replaceItem(newReservationID(t), "guide/image.png", data, original))[0]
	if res.State != reservations.StateRegistered || res.Path != "image-2.png" || res.KeptBoth == nil || res.KeptBoth.Path != "image.png" ||
		res.KeptBoth.SHA256 != sha256Hex([]byte("alice's version")) {
		t.Fatalf("register: %+v %+v", res.Result, res.KeptBoth)
	}

	if os.Geteuid() == 0 {
		return
	}
	e.writeFile("image.png", string(original))
	if err := os.Chmod(filepath.Join(e.project, "docs", "guide", "image.png"), 0); err != nil {
		t.Fatal(err)
	}
	res = e.register("bob", replaceItem(newReservationID(t), "guide/image.png", data, original))[0]
	if res.State != reservations.StateRegistered || res.Path != "image.png" || res.KeptBoth != nil {
		t.Errorf("unreadable file at the path: %+v", res.Result)
	}
}
