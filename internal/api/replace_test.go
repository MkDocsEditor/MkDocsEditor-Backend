package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/collab"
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
