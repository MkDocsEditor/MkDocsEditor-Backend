package api

import (
	"bytes"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/collab"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/configuration"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/references"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki/wikitest"
)

// server-info lists models while model rendering is on, models-scad while .scad files render
func TestModelFeatures(t *testing.T) {
	for _, c := range []struct {
		name       string
		models     configuration.ModelsConfiguration
		want, scad bool
	}{
		{"with openscad", configuration.ModelsConfiguration{}, true, true},
		{"without openscad", configuration.ModelsConfiguration{OpenSCAD: "/nonexistent/openscad"}, true, false},
		{"disabled", configuration.ModelsConfiguration{Disabled: true}, false, false},
	} {
		e := newRestTestEnv(t, withModels(t, c.models))
		rec := e.do(http.MethodGet, "/server-info/", nil, "")
		expectStatus(t, rec, http.StatusOK)
		f := decode[ServerInfoResponse](t, rec).Features
		if slices.Contains(f, FeatureModels) != c.want || slices.Contains(f, FeatureModelsSCAD) != c.scad {
			t.Errorf("%s: features %v", c.name, f)
		}
	}
}

// image references to models count like any image reference: backlinks find them, moves
// rewrite them
func TestModelReferences(t *testing.T) {
	e := newRestTestEnv(t, withModels(t, configuration.ModelsConfiguration{Disabled: true}))
	page := filepath.Join(e.tm.RootPath(), "werkstatt.md")
	if err := os.WriteFile(page, []byte("# Werkstatt\n![Halter](parts/holder.scad)\n![Box](parts/box.stl \"Box\")\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.tm.CreateItemTree()

	for _, name := range []string{"holder.scad", "box.stl"} {
		var result Backlinks
		e.getJSON("/resource/"+e.resource(name).ID+"/backlinks/", &result)
		if len(result.Backlinks) != 1 || result.Backlinks[0].Kind != references.RefKindImage || result.Backlinks[0].Source.Path != "werkstatt.md" {
			t.Errorf("%s: %+v", name, result.Backlinks)
		}
	}

	expectStatus(t, e.doJSON(http.MethodPut, "/resource/"+e.resource("holder.scad").ID+"/", RenameRequest{Name: "Halter 2.scad"}), http.StatusOK)
	e.move(collab.MoveRequest{Type: wiki.TypeResource, ID: e.resource("box.stl").ID, Parent: wiki.RootSectionID}, http.StatusOK)
	if got := e.read("werkstatt.md"); got != "# Werkstatt\n![Halter](parts/Halter%202.scad)\n![Box](box.stl \"Box\")\n" {
		t.Errorf("werkstatt.md: %q", got)
	}
}

// a stand-in for openscad: FAIL fails like a syntax error, SLEEP takes 30 s, everything else
// renders one triangle, named after a checksum of the file, the files it includes (next to it
// or in OPENSCADPATH) and its "// dep: path" lines, which also become dependencies
const testOpenSCAD = `#!/bin/sh
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out=$2; shift 2;;
    -d) deps=$2; shift 2;;
    *) in=$1; shift;;
  esac
done
if grep -q FAIL "$in"; then echo "ERROR: Parser error: syntax error in file $in, line 1"; exit 1; fi
grep -q SLEEP "$in" && sleep 30
files="$in"
for f in $(sed -n 's|^include <\(.*\)>|\1|p; s|^// dep: ||p' "$in"); do
  [ -f "$f" ] || f="$OPENSCADPATH/$f"
  [ -f "$f" ] && files="$files $f"
done
sum=$(cat $files | cksum | cut -d' ' -f1)
printf 'solid t%s\n facet normal 0 0 1\n  outer loop\n   vertex 0 0 0\n   vertex 10 0 0\n   vertex 0 10 5\n  endloop\n endfacet\nendsolid t\n' "$sum" > "$out"
{
  printf '%s: \\\n' "$out"
  sed -n 's|^// dep: ||p' "$in" | while read -r d; do printf '\t%s \\\n' "$d"; done
  printf '\t%s\n' "$in"
} > "$deps"
`

const testSTL = `solid cube
facet normal 0 0 1
 outer loop
  vertex 0 0 10
  vertex 10 0 10
  vertex 10 10 10
 endloop
endfacet
facet normal 0 -1 0
 outer loop
  vertex 0 0 0
  vertex 10 0 0
  vertex 10 0 10
 endloop
endfacet
endsolid cube
`

// withModels adds models to the test wiki and configures model rendering
func withModels(t *testing.T, models configuration.ModelsConfiguration) func(c *configuration.Configuration) {
	return func(c *configuration.Configuration) {
		docs := filepath.Join(c.MkDocs.ProjectPath, "docs", "parts")
		if err := os.MkdirAll(docs, 0o755); err != nil {
			t.Fatal(err)
		}
		files := map[string]string{"box.stl": testSTL, "holder.scad": "cube(1);\n", "broken.scad": "FAIL\n", "slow.scad": "SLEEP\n"}
		for name, content := range files {
			if err := os.WriteFile(filepath.Join(docs, name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if models.OpenSCAD == "" {
			script := filepath.Join(t.TempDir(), "openscad")
			if err := os.WriteFile(script, []byte(testOpenSCAD), 0o755); err != nil {
				t.Fatal(err)
			}
			models.OpenSCAD = script
		}
		c.Server.Models = models
	}
}

func (e *restTestEnv) resource(name string) *wiki.Resource {
	e.t.Helper()
	r := wikitest.FindResource(e.tm.Root(), name)
	if r == nil {
		e.t.Fatalf("no resource %s", name)
	}
	return r
}

func TestModelEndpoints(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake openscad is a shell script")
	}
	e := newRestTestEnv(t, withModels(t, configuration.ModelsConfiguration{Timeout: 300 * time.Millisecond}))
	box, holder := e.resource("box.stl"), e.resource("holder.scad")

	rec := e.do(http.MethodGet, "/resource/"+holder.ID+"/", nil, "")
	expectStatus(t, rec, http.StatusOK)
	if got := decode[wiki.Resource](t, rec); !got.Model || !got.Thumbnail || got.Kind != wiki.ResourceKindText || got.MimeType != "application/x-openscad" {
		t.Errorf(".scad resource %+v", got)
	}
	if !box.Model || !box.Thumbnail {
		t.Errorf(".stl resource %+v", box)
	}

	// .stl: the file itself
	rec = e.do(http.MethodGet, "/resource/"+box.ID+"/model/", nil, "")
	expectStatus(t, rec, http.StatusOK)
	if rec.Header().Get("Content-Type") != "model/stl" || rec.Body.String() != testSTL {
		t.Errorf(".stl model: %s %q", rec.Header().Get("Content-Type"), rec.Body.String())
	}

	// .scad: the render
	rec = e.do(http.MethodGet, "/resource/"+holder.ID+"/model/", nil, "")
	expectStatus(t, rec, http.StatusOK)
	if rec.Header().Get("Content-Type") != "model/stl" || !bytes.HasPrefix(rec.Body.Bytes(), []byte("solid t")) {
		t.Errorf(".scad model: %s %q", rec.Header().Get("Content-Type"), rec.Body.String())
	}
	req := httptest.NewRequest(http.MethodGet, APIPrefix+"/resource/"+holder.ID+"/model/", nil)
	req.Header.Set("If-None-Match", rec.Header().Get("ETag"))
	expectStatus(t, e.doRequest(req), http.StatusNotModified)

	// thumbnails in the sizes of the Android app and the web client
	for _, r := range []*wiki.Resource{box, holder} {
		etags := map[string]bool{}
		for _, size := range []int{256, 512} {
			rec = e.do(http.MethodGet, "/resource/"+r.ID+"/thumbnail/?size="+strconv.Itoa(size), nil, "")
			expectStatus(t, rec, http.StatusOK)
			img, err := png.Decode(bytes.NewReader(rec.Body.Bytes()))
			if err != nil || rec.Header().Get("Content-Type") != "image/png" {
				t.Fatalf("%s %d: %s, %v", r.Name, size, rec.Header().Get("Content-Type"), err)
			}
			if b := img.Bounds(); max(b.Dx(), b.Dy()) != size {
				t.Errorf("%s %d: %dx%d", r.Name, size, b.Dx(), b.Dy())
			}
			etags[rec.Header().Get("ETag")] = true
		}
		if len(etags) != 2 {
			t.Errorf("%s: the sizes share an ETag", r.Name)
		}
	}

	// failures
	for name, code := range map[string]string{"broken.scad": CodeModelRenderFailed, "slow.scad": CodeModelRenderTimeout} {
		for _, path := range []string{"/model/", "/thumbnail/?size=256"} {
			rec = e.do(http.MethodGet, "/resource/"+e.resource(name).ID+path, nil, "")
			expectJSONError(t, rec, http.StatusUnprocessableEntity)
			if got := decode[ErrorResult](t, rec); got.Code != code || got.Message == "" {
				t.Errorf("%s %s: %+v", name, path, got)
			}
		}
	}
	rec = e.do(http.MethodGet, "/resource/"+e.resource("broken.scad").ID+"/model/", nil, "")
	if got := decode[ErrorResult](t, rec); got.Message != "ERROR: Parser error: syntax error in file parts/broken.scad, line 1" {
		t.Errorf("message %q", got.Message)
	}

	// other resources have no model
	expectJSONError(t, e.do(http.MethodGet, "/resource/unknown/model/", nil, ""), http.StatusNotFound)
	expectJSONError(t, e.do(http.MethodGet, "/resource/unknown/thumbnail/", nil, ""), http.StatusNotFound)
}

// expectJSONError checks the status and that an error answer is JSON, not the content type of
// a model or thumbnail
func expectJSONError(t *testing.T, rec *httptest.ResponseRecorder, status int) {
	t.Helper()
	expectStatus(t, rec, status)
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type %q of a %d, want application/json", ct, status)
	}
}

func TestModelRenderingDisabled(t *testing.T) {
	e := newRestTestEnv(t, withModels(t, configuration.ModelsConfiguration{Disabled: true}))
	box, holder := e.resource("box.stl"), e.resource("holder.scad")
	if !box.Model || box.Thumbnail || holder.Model || holder.Thumbnail {
		t.Errorf("box %+v, holder %+v", box, holder)
	}
	expectStatus(t, e.do(http.MethodGet, "/resource/"+box.ID+"/model/", nil, ""), http.StatusOK)
	expectJSONError(t, e.do(http.MethodGet, "/resource/"+box.ID+"/thumbnail/", nil, ""), http.StatusNotFound)
	expectJSONError(t, e.do(http.MethodGet, "/resource/"+holder.ID+"/model/", nil, ""), http.StatusNotFound)
	expectJSONError(t, e.do(http.MethodGet, "/resource/"+holder.ID+"/thumbnail/", nil, ""), http.StatusNotFound)
}

func TestModelWithoutOpenSCAD(t *testing.T) {
	e := newRestTestEnv(t, withModels(t, configuration.ModelsConfiguration{OpenSCAD: "/nonexistent/openscad"}))
	box, holder := e.resource("box.stl"), e.resource("holder.scad")
	if !box.Model || !box.Thumbnail || holder.Model || holder.Thumbnail {
		t.Errorf("box %+v, holder %+v", box, holder)
	}
	expectStatus(t, e.do(http.MethodGet, "/resource/"+box.ID+"/thumbnail/", nil, ""), http.StatusOK)
	expectJSONError(t, e.do(http.MethodGet, "/resource/"+holder.ID+"/model/", nil, ""), http.StatusNotFound)
}
