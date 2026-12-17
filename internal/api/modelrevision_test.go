package api

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/collab"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/configuration"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki/wikitest"
)

// getModel sends GET /resource/{id}/model/ with extra headers and returns the status, the
// ETag without quotes and the body
func (e *syncEnv) getModel(id string, header map[string]string) (int, string, string) {
	e.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, e.http.URL+APIPrefix+"/resource/"+id+"/model/", nil)
	req.Header.Set("Authorization", authHeader(e.t, e.authn, "carol", testPasswords["carol"]))
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	return resp.StatusCode, strings.Trim(resp.Header.Get("ETag"), `"`), string(body)
}

// model fetches GET /resource/{id}/model/ and returns its ETag without quotes and the body
func (e *syncEnv) model(id string) (string, string) {
	e.t.Helper()
	status, etag, body := e.getModel(id, nil)
	if status != http.StatusOK {
		e.t.Fatalf("model of %s: %d %s", id, status, body)
	}
	return etag, body
}

// modelRevision returns the modelRevision of a resource in GET /resource/{id}/
func (e *syncEnv) modelRevision(name string) string {
	e.t.Helper()
	r := wikitest.FindResource(e.tm.Root(), name)
	if r == nil {
		e.t.Fatalf("no resource %s", name)
	}
	rec := e.do(http.MethodGet, "/resource/"+r.ID+"/", "carol")
	var got wiki.Resource
	if err := json.Unmarshal(rec.bytes(), &got); err != nil {
		e.t.Fatal(err)
	}
	return got.ModelRevision
}

func (e *syncEnv) resourceID(name string) string {
	e.t.Helper()
	r := wikitest.FindResource(e.tm.Root(), name)
	if r == nil {
		e.t.Fatalf("no resource %s", name)
	}
	return r.ID
}

// touchDocs moves the modification time of a file in the docs folder forward
func (e *syncEnv) touchDocs(rel string, d time.Duration) {
	e.t.Helper()
	later := time.Now().Add(d)
	if err := os.Chtimes(filepath.Join(e.tm.RootPath(), filepath.FromSlash(rel)), later, later); err != nil {
		e.t.Fatal(err)
	}
}

// Live reload of model viewers (docs/models.md): an edit of a file that a .scad file includes,
// seen by the file watcher, sends tree-changed, and the tree has a new modelRevision that is
// the ETag of the new model
func TestModelRevisionLiveReload(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake openscad is a shell script")
	}
	e := newSyncEnv(t, withModels(t, configuration.ModelsConfiguration{}))
	e.writeFile("parts/lib.scad", "module x() {}\n")
	e.writeFile("parts/uses.scad", "include <lib.scad>\ninclude <extra.scad>\nx();\n")
	e.tm.CreateItemTree()
	watcher, err := wiki.NewFileWatcher(e.tm.RootPath(), e.tm.CreateItemTree)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(watcher.Close)
	ev := dialEvents(t, e, "carol", false)
	eventually(t, "snapshot", func() bool { return ev.last(collab.MsgOnline) != nil })

	uses, box := e.resourceID("uses.scad"), e.resourceID("box.stl")
	rev := e.modelRevision("uses.scad")
	etag, body := e.model(uses)
	if rev == "" || etag != rev {
		t.Fatalf("modelRevision %q, ETag %q", rev, etag)
	}
	stlRev := e.modelRevision("box.stl")
	if etag, _ := e.model(box); stlRev == "" || etag != stlRev {
		t.Fatalf(".stl modelRevision %q, ETag %q", stlRev, etag)
	}

	// the included file changes its content, not its size
	n := ev.count(collab.MsgTreeChanged)
	e.writeFile("parts/lib.scad", "module y() {}\n")
	e.touchDocs("parts/lib.scad", time.Minute)
	eventually(t, "tree-changed after the include changed", func() bool { return ev.count(collab.MsgTreeChanged) > n })
	eventually(t, "new modelRevision", func() bool { return e.modelRevision("uses.scad") != rev })
	rev2 := e.modelRevision("uses.scad")
	etag2, body2 := e.model(uses)
	if etag2 != rev2 {
		t.Errorf("modelRevision %q, ETag %q after the include changed", rev2, etag2)
	}
	if body2 == body {
		t.Error("the model did not change with the included file")
	}

	// a missing include is created
	n = ev.count(collab.MsgTreeChanged)
	e.writeFile("parts/extra.scad", "module e() {}\n")
	eventually(t, "tree-changed after the include was created", func() bool { return ev.count(collab.MsgTreeChanged) > n })
	eventually(t, "new modelRevision", func() bool { return e.modelRevision("uses.scad") != rev2 })
	if etag3, body3 := e.model(uses); etag3 != e.modelRevision("uses.scad") || body3 == body2 {
		t.Errorf("after the include was created: ETag %q, modelRevision %q, body changed %v", etag3, e.modelRevision("uses.scad"), body3 != body2)
	}

	// an .stl file changes
	e.writeFile("parts/box.stl", testSTL+"\n")
	eventually(t, "new .stl modelRevision", func() bool { return e.modelRevision("box.stl") != stlRev })
	if etag, body := e.model(box); etag != e.modelRevision("box.stl") || body != testSTL+"\n" {
		t.Errorf(".stl ETag %q, modelRevision %q, body %q", etag, e.modelRevision("box.stl"), body)
	}
}

// the .stl answer goes through http.ServeContent: If-None-Match with the ETag answers 304,
// ranges work
func TestModelSTLConditionalAndRange(t *testing.T) {
	e := newSyncEnv(t, withModels(t, configuration.ModelsConfiguration{Disabled: true}))
	box := e.resourceID("box.stl")
	etag, _ := e.model(box)
	if etag == "" || etag != e.modelRevision("box.stl") {
		t.Fatalf("ETag %q, modelRevision %q", etag, e.modelRevision("box.stl"))
	}
	if status, _, body := e.getModel(box, map[string]string{"If-None-Match": `"` + etag + `"`}); status != http.StatusNotModified || body != "" {
		t.Errorf("If-None-Match: %d %q", status, body)
	}
	if status, _, _ := e.getModel(box, map[string]string{"If-None-Match": `"other"`}); status != http.StatusOK {
		t.Errorf("If-None-Match with another ETag: %d", status)
	}
	if status, _, body := e.getModel(box, map[string]string{"Range": "bytes=0-4"}); status != http.StatusPartialContent || body != testSTL[:5] {
		t.Errorf("Range: %d %q", status, body)
	}
	// If-Range with the ETag: the range; with an old one: the whole file
	if status, _, body := e.getModel(box, map[string]string{"Range": "bytes=0-4", "If-Range": `"` + etag + `"`}); status != http.StatusPartialContent || body != testSTL[:5] {
		t.Errorf("If-Range: %d %q", status, body)
	}
	if status, _, body := e.getModel(box, map[string]string{"Range": "bytes=0-4", "If-Range": `"old"`}); status != http.StatusOK || body != testSTL {
		t.Errorf("If-Range with an old ETag: %d %q", status, body)
	}
}

// waitRevision waits until the modelRevision of a resource is want, which a tree rebuild
// scheduled by the model answer brings without any change in the docs folder
func waitRevision(t *testing.T, e *syncEnv, ev *eventsClient, n int, name, want string) {
	t.Helper()
	eventually(t, "modelRevision of "+name+" follows the render", func() bool { return e.modelRevision(name) == want })
	eventually(t, "tree-changed", func() bool { return ev.count(collab.MsgTreeChanged) > n })
}

// A render can know more than the tree: files of import() that the include check does not
// see, and changed files in library folders, which the file watcher does not see. The model
// answer then rebuilds the tree, so tree-changed carries the new revision.
func TestModelRevisionFollowsRender(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake openscad is a shell script")
	}
	lib := t.TempDir()
	if err := os.WriteFile(filepath.Join(lib, "shared2.scad"), []byte("module s() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e := newSyncEnv(t, withModels(t, configuration.ModelsConfiguration{LibraryPaths: []string{lib}}))
	e.writeFile("parts/part.stl", testSTL)
	e.writeFile("parts/imports.scad", "// dep: part.stl\ncube(1);\n")
	// shared2.scad is not next to the file: it comes from the library folder
	e.writeFile("parts/withlib.scad", "include <shared2.scad>\ns();\n")
	e.tm.CreateItemTree()
	ev := dialEvents(t, e, "carol", false)
	eventually(t, "snapshot", func() bool { return ev.last(collab.MsgOnline) != nil })

	// import() before the first render
	imports := e.resourceID("imports.scad")
	before := e.modelRevision("imports.scad")
	n := ev.count(collab.MsgTreeChanged)
	etag, _ := e.model(imports)
	if etag == before {
		t.Fatal("the include check saw the import, the test proves nothing")
	}
	waitRevision(t, e, ev, n, "imports.scad", etag)

	// the imported file changes, the next answer and the tree agree again
	e.touchDocs("parts/part.stl", time.Minute)
	e.tm.CreateItemTree()
	rev := e.modelRevision("imports.scad")
	if etag2, _ := e.model(imports); etag2 != rev || rev == etag {
		t.Errorf("after the import changed: ETag %q, modelRevision %q (was %q)", etag2, rev, etag)
	}

	// a library file outside the docs changes: nothing in the docs folder changes
	withlib := e.resourceID("withlib.scad")
	etag, body := e.model(withlib)
	if rev := e.modelRevision("withlib.scad"); etag != rev {
		t.Fatalf("ETag %q, modelRevision %q", etag, rev)
	}
	if err := os.WriteFile(filepath.Join(lib, "shared2.scad"), []byte("module t() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(filepath.Join(lib, "shared2.scad"), later, later); err != nil {
		t.Fatal(err)
	}
	n = ev.count(collab.MsgTreeChanged)
	etag2, body2 := e.model(withlib)
	if etag2 == etag || body2 == body {
		t.Fatalf("the render did not follow the library file: ETag %q (was %q)", etag2, etag)
	}
	waitRevision(t, e, ev, n, "withlib.scad", etag2)

	// the tree agrees now: no more rebuilds
	n = ev.count(collab.MsgTreeChanged)
	e.model(withlib)
	time.Sleep(400 * time.Millisecond)
	if ev.count(collab.MsgTreeChanged) != n {
		t.Error("a model answer that matches the tree rebuilt it")
	}
}

// resources without a model have no modelRevision in their JSON
func TestModelRevisionOnlyForModels(t *testing.T) {
	e := newRestTestEnv(t, withModels(t, configuration.ModelsConfiguration{OpenSCAD: "/nonexistent/openscad"}))
	for name, want := range map[string]bool{"box.stl": true, "holder.scad": false} {
		rec := e.do(http.MethodGet, "/resource/"+e.resource(name).ID+"/", nil, "")
		expectStatus(t, rec, http.StatusOK)
		if got := strings.Contains(rec.Body.String(), `"modelRevision"`); got != want {
			t.Errorf("%s: %s", name, rec.Body.String())
		}
	}
}
