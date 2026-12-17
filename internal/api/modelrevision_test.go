package api

import (
	"encoding/json"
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

// modelETag fetches GET /resource/{id}/model/ and returns its ETag without quotes
func (e *syncEnv) modelETag(id string) string {
	e.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, e.http.URL+APIPrefix+"/resource/"+id+"/model/", nil)
	req.Header.Set("Authorization", authHeader(e.t, e.authn, "carol", testPasswords["carol"]))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("model of %s: %d", id, resp.StatusCode)
	}
	return strings.Trim(resp.Header.Get("ETag"), `"`)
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

// Live reload of model viewers (docs/models.md): an edit of a file that a .scad file includes,
// seen by the file watcher, sends tree-changed, and the tree has a new modelRevision that is
// the ETag of the model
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

	uses := wikitest.FindResource(e.tm.Root(), "uses.scad").ID
	box := wikitest.FindResource(e.tm.Root(), "box.stl").ID
	rev := e.modelRevision("uses.scad")
	if etag := e.modelETag(uses); rev == "" || etag != rev {
		t.Fatalf("modelRevision %q, ETag %q", rev, etag)
	}
	stlRev := e.modelRevision("box.stl")
	if etag := e.modelETag(box); stlRev == "" || etag != stlRev {
		t.Fatalf(".stl modelRevision %q, ETag %q", stlRev, etag)
	}

	// the included file changes its content, not its size
	n := ev.count(collab.MsgTreeChanged)
	e.writeFile("parts/lib.scad", "module y() {}\n")
	later := time.Now().Add(time.Minute)
	if err = os.Chtimes(filepath.Join(e.tm.RootPath(), "parts", "lib.scad"), later, later); err != nil {
		t.Fatal(err)
	}
	eventually(t, "tree-changed after the include changed", func() bool { return ev.count(collab.MsgTreeChanged) > n })
	eventually(t, "new modelRevision", func() bool { return e.modelRevision("uses.scad") != rev })
	rev2 := e.modelRevision("uses.scad")
	if etag := e.modelETag(uses); etag != rev2 {
		t.Errorf("modelRevision %q, ETag %q after the include changed", rev2, etag)
	}

	// a missing include is created
	n = ev.count(collab.MsgTreeChanged)
	e.writeFile("parts/extra.scad", "module e() {}\n")
	eventually(t, "tree-changed after the include was created", func() bool { return ev.count(collab.MsgTreeChanged) > n })
	eventually(t, "new modelRevision", func() bool { return e.modelRevision("uses.scad") != rev2 })

	// an .stl file changes
	e.writeFile("parts/box.stl", testSTL+"\n")
	eventually(t, "new .stl modelRevision", func() bool { return e.modelRevision("box.stl") != stlRev })
	if etag, rev := e.modelETag(box), e.modelRevision("box.stl"); etag != rev {
		t.Errorf(".stl ETag %q, modelRevision %q", etag, rev)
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
