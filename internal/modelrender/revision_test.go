package modelrender

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/configuration"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
)

// touch moves the modification time of a file in the docs folder forward
func (e *renderEnv) touch(rel string, d time.Duration) {
	e.t.Helper()
	later := time.Now().Add(d)
	if err := os.Chtimes(filepath.Join(e.docs, rel), later, later); err != nil {
		e.t.Fatal(err)
	}
}

func TestRevisionSTL(t *testing.T) {
	e := newRenderEnv(t, nil)
	res := e.write("parts/box.stl", string(binarySTL(cubeTriangles(20))))
	rev := e.r.Revision(res)
	if rev == "" {
		t.Fatal("no revision")
	}
	// the thumbnail key is the revision and the size
	if _, key, err := e.r.PNG(t.Context(), res, 256); err != nil || key != rev+"-256" {
		t.Errorf("thumbnail key %q, revision %q, %v", key, rev, err)
	}
	e.touch("parts/box.stl", time.Minute)
	if rev2 := e.r.Revision(e.resource("parts/box.stl")); rev2 == rev || rev2 == "" {
		t.Errorf("revision after an edit %q, was %q", rev2, rev)
	}

	// no revision without a model
	if rev := e.r.Revision(e.write("photo.png", "x")); rev != "" {
		t.Errorf("revision of a picture %q", rev)
	}
	off := New(configuration.ModelsConfiguration{OpenSCAD: "/nonexistent/openscad"}, e.docs, t.TempDir())
	if rev := off.Revision(e.write("holder.scad", "cube(1);\n")); rev != "" {
		t.Errorf("revision of a .scad file without openscad %q", rev)
	}
	if rev := off.Revision(res); rev == "" {
		t.Error("no revision of an .stl file without openscad")
	}
}

func TestRevisionSCAD(t *testing.T) {
	e := newRenderEnv(t, nil)
	e.write("parts/lib.scad", "module x() {}\n")
	res := e.write("parts/holder.scad", "include <lib.scad>\ninclude <extra.scad>\n// dep: lib.scad\nx();\n")

	// before the first render, the include check predicts the files of the render
	before := e.r.Revision(res)
	if e.runs() != 0 {
		t.Fatal("Revision rendered")
	}
	m, err := e.r.SCAD(t.Context(), res)
	if err != nil {
		t.Fatal(err)
	}
	if m.Key != before {
		t.Errorf("revision before the first render %q, render key %q", before, m.Key)
	}
	after := e.r.Revision(res)
	if after != m.Key {
		t.Errorf("revision after the render %q, render key %q", after, m.Key)
	}
	if _, key, err := e.r.PNG(t.Context(), res, 128); err != nil || key != after+"-128" {
		t.Errorf("thumbnail key %q, revision %q, %v", key, after, err)
	}

	// an included file changes: the source is the same, the revision is not, and equals the
	// key of the next render
	e.touch("parts/lib.scad", time.Minute)
	changed := e.r.Revision(res)
	if changed == after {
		t.Fatal("revision unchanged after the included file changed")
	}
	if m, err = e.r.SCAD(t.Context(), res); err != nil || m.Key != changed {
		t.Errorf("render key %q, revision %q, %v", m.Key, changed, err)
	}

	// a missing include is added
	e.write("parts/extra.scad", "module e() {}\n")
	added := e.r.Revision(res)
	if added == changed {
		t.Fatal("revision unchanged after the missing include was added")
	}

	// the included file now includes another one: its changes count too, without a render
	// (the render of the previous change may have failed)
	e.write("parts/lib.scad", "include <deep.scad>\nmodule x() {}\n")
	e.write("parts/deep.scad", "FAIL\n")
	r1 := e.r.Revision(res)
	e.write("parts/deep.scad", "module d() {}\n")
	e.touch("parts/deep.scad", 2*time.Minute)
	if r2 := e.r.Revision(res); r2 == r1 {
		t.Error("revision unchanged after a file of a new include changed")
	}

	// a file only the render found (import()) counts after the render
	e.write("parts/part.stl", "solid p\nendsolid p\n")
	res = e.write("parts/imports.scad", "// dep: part.stl\ncube(1);\n")
	if _, err = e.r.SCAD(t.Context(), res); err != nil {
		t.Fatal(err)
	}
	r1 = e.r.Revision(res)
	e.touch("parts/part.stl", time.Minute)
	if r2 := e.r.Revision(res); r2 == r1 {
		t.Error("revision unchanged after an imported file changed")
	}
	runs := e.runs()

	// the tree no longer has a version: its cached revision is forgotten
	e.r.TreeChanged(&wiki.Section{Resources: []*wiki.Resource{res}})
	e.r.revMu.Lock()
	n := len(e.r.revisions)
	e.r.revMu.Unlock()
	if n != 1 {
		t.Errorf("%d cached revisions after the tree change, want 1", n)
	}
	if e.runs() != runs {
		t.Error("Revision rendered")
	}
}

// a new version of the .scad file that does not render keeps the files of the last render
// of the file, so an edit of an imported file still changes the revision
func TestRevisionKeepsImportsAcrossVersions(t *testing.T) {
	e := newRenderEnv(t, nil)
	e.write("part.stl", "solid p\nendsolid p\n")
	res := e.write("holder.scad", "// dep: part.stl\ncube(1);\n")
	if _, err := e.r.SCAD(t.Context(), res); err != nil {
		t.Fatal(err)
	}
	e.write("holder.scad", "// dep: part.stl\nFAIL\n")
	e.touch("holder.scad", time.Minute)
	res = e.resource("holder.scad")
	if _, err := e.r.SCAD(t.Context(), res); err == nil {
		t.Fatal("FAIL rendered")
	}
	e.r.TreeChanged(&wiki.Section{Resources: []*wiki.Resource{res}})
	r1 := e.r.Revision(res)
	e.touch("part.stl", 2*time.Minute)
	if r2 := e.r.Revision(res); r2 == r1 {
		t.Error("revision unchanged after the imported file of the last render changed")
	}
}

// the include check of the revision does not read huge files: they count by their version
func TestRevisionLargeInclude(t *testing.T) {
	e := newRenderEnv(t, nil)
	e.write("big.scad", "include <deeper.scad>\n"+strings.Repeat("// padding\n", maxScanBytes/10))
	e.write("deeper.scad", "module d() {}\n")
	res := e.write("holder.scad", "include <big.scad>\ncube(1);\n")
	deps := e.r.revisionDeps(res, sourceKey(res))
	if !slices.Contains(deps, filepath.Join(e.docs, "big.scad")) || slices.Contains(deps, filepath.Join(e.docs, "deeper.scad")) {
		t.Errorf("deps %v: want big.scad, not the includes of it", deps)
	}
	r1 := e.r.Revision(res)
	e.touch("big.scad", time.Minute)
	if r2 := e.r.Revision(res); r2 == r1 {
		t.Error("revision unchanged after the large include changed")
	}
	// the render reads it without the limit
	scanned, err := e.r.checkIncludes(res.Path, 0)
	if err != nil || !slices.Contains(scanned, filepath.Join(e.docs, "deeper.scad")) {
		t.Errorf("render include check %v, %v", scanned, err)
	}
}
