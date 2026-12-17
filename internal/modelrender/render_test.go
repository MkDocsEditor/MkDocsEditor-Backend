package modelrender

import (
	"bytes"
	"context"
	"errors"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/configuration"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
)

// fakeOpenSCAD is a stand-in for openscad that the tests control through the .scad file:
// FAIL fails like a syntax error, SLEEP takes 30 s, SLOW 300 ms, "// dep: path" lines become
// dependencies, TOUCH changes lib.scad next to the file during the run, BIG writes 2 MB. A
// relative input fails, it could be taken for an option. Every run appends "start" and "end"
// to the log.
const fakeOpenSCAD = `#!/bin/sh
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out=$2; shift 2;;
    -d) deps=$2; shift 2;;
    *) in=$1; shift;;
  esac
done
case "$in" in
  /*) ;;
  *) echo "ERROR: relative input $in"; exit 1;;
esac
echo start >> "LOG"
grep -q TOUCH "$in" && sleep 0.05 && touch "$(dirname "$in")/lib.scad"
if grep -q BIG "$in"; then
  head -c 2000000 /dev/zero > "$out"
  printf '%s: \\\n\t%s\n' "$out" "$in" > "$deps"
  echo end >> "LOG"
  exit 0
fi
if grep -q FAIL "$in"; then
  echo "Geometries in cache: 1"
  echo "ERROR: Parser error: syntax error in file $in, line 1"
  echo "ECHO: \"secret\""
  echo end >> "LOG"
  exit 1
fi
grep -q SLEEP "$in" && sleep 30
grep -q SLOW "$in" && sleep 0.3
printf 'solid t\n facet normal 0 0 1\n  outer loop\n   vertex 0 0 0\n   vertex 10 0 0\n   vertex 0 10 5\n  endloop\n endfacet\nendsolid t\n' > "$out"
{
  printf '%s: \\\n' "$out"
  sed -n 's|^// dep: ||p' "$in" | while read -r d; do printf '\t%s \\\n' "$d"; done
  printf '\t%s\n' "$in"
} > "$deps"
echo end >> "LOG"
`

type renderEnv struct {
	t    *testing.T
	docs string
	log  string
	r    *Renderer
}

func newRenderEnv(t *testing.T, configure func(c *configuration.ModelsConfiguration)) *renderEnv {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake openscad is a shell script")
	}
	base := t.TempDir()
	e := &renderEnv{t: t, docs: filepath.Join(base, "docs"), log: filepath.Join(base, "openscad.log")}
	if err := os.MkdirAll(e.docs, 0o755); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(base, "openscad")
	if err := os.WriteFile(script, []byte(strings.ReplaceAll(fakeOpenSCAD, "LOG", e.log)), 0o755); err != nil {
		t.Fatal(err)
	}
	conf := configuration.ModelsConfiguration{OpenSCAD: script}
	if configure != nil {
		configure(&conf)
	}
	e.r = New(conf, e.docs, filepath.Join(base, "state"))
	return e
}

// write creates a file in the docs folder and returns its resource
func (e *renderEnv) write(rel, content string) *wiki.Resource {
	e.t.Helper()
	path := filepath.Join(e.docs, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		e.t.Fatal(err)
	}
	return e.resource(rel)
}

func (e *renderEnv) resource(rel string) *wiki.Resource {
	e.t.Helper()
	path := filepath.Join(e.docs, rel)
	info, err := os.Stat(path)
	if err != nil {
		e.t.Fatal(err)
	}
	return &wiki.Resource{Path: path, RelPath: rel, Filesize: info.Size(), ModTime: info.ModTime(), MimeType: wiki.MimeTypeOf(rel)}
}

// runs is the number of openscad runs so far
func (e *renderEnv) runs() int {
	data, _ := os.ReadFile(e.log)
	return strings.Count(string(data), "start")
}

// scadOf renders a .scad resource and returns the STL, cached or not
func scadOf(r *Renderer, ctx context.Context, res *wiki.Resource) ([]byte, string, error) {
	m, err := r.SCAD(ctx, res)
	if err != nil || m.Path == "" {
		return m.Data, m.Key, err
	}
	data, err := os.ReadFile(m.Path)
	return data, m.Key, err
}

func TestRenderEditDuringRender(t *testing.T) {
	e := newRenderEnv(t, nil)
	e.write("lib.scad", "module x() {}\n")
	// the fake openscad changes lib.scad while it runs
	res := e.write("holder.scad", "include <lib.scad>\nTOUCH\n")
	m, err := e.r.SCAD(t.Context(), res)
	if err != nil || m.Path != "" || len(m.Data) == 0 {
		t.Fatalf("model %+v, %v", m, err)
	}
	if _, err = os.Stat(filepath.Join(e.r.dir, sourceKey(res)+".deps")); !os.IsNotExist(err) {
		t.Errorf("a render with a changed dependency was cached")
	}
	// it is served, but rendered again next time
	if _, _, err = scadOf(e.r, t.Context(), res); err != nil || e.runs() != 2 {
		t.Errorf("%d runs, %v", e.runs(), err)
	}
}

func TestRenderTooLarge(t *testing.T) {
	e := newRenderEnv(t, func(c *configuration.ModelsConfiguration) { c.MaxModelBytes = 1 << 20 })
	res := e.write("big.scad", "BIG\n")
	_, _, err := scadOf(e.r, t.Context(), res)
	if msg := renderError(t, err).Message; !strings.Contains(msg, "more than 1 MiB") {
		t.Errorf("message %q", msg)
	}
	big := e.write("big.stl", "solid x\n"+strings.Repeat(" ", 2<<20))
	if _, _, err = e.r.PNG(t.Context(), big, 256); !strings.Contains(renderError(t, err).Message, "more than 1 MiB") {
		t.Errorf("thumbnail: %v", err)
	}
}

// with a relative docs folder, paths still reach openscad absolute: a file named "-x.scad"
// is no option
func TestRenderRelativeDocsRoot(t *testing.T) {
	e := newRenderEnv(t, nil)
	e.write("-x.scad", "cube(1);\n")
	t.Chdir(e.docs)
	r := New(configuration.ModelsConfiguration{OpenSCAD: e.r.binary}, ".", "../state-relative")
	info, err := os.Stat("-x.scad")
	if err != nil {
		t.Fatal(err)
	}
	res := &wiki.Resource{Path: "-x.scad", RelPath: "-x.scad", Filesize: info.Size(), ModTime: info.ModTime(), MimeType: wiki.MimeTypeOpenSCAD}
	if _, _, err = scadOf(r, t.Context(), res); err != nil {
		t.Fatal(err)
	}
	if _, _, err = r.PNG(t.Context(), res, 256); err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(r.dir) || !filepath.IsAbs(r.root) {
		t.Errorf("dir %s, root %s", r.dir, r.root)
	}
}

func TestDanglingSymlinks(t *testing.T) {
	e := newRenderEnv(t, nil)
	target := filepath.Join(filepath.Dir(e.docs), "later.stl")
	for _, name := range []string{"dangling.stl", "dangling.scad"} {
		if err := os.Symlink(target, filepath.Join(e.docs, name)); err != nil {
			t.Fatal(err)
		}
	}
	if e.r.allowed(filepath.Join(e.docs, "dangling.stl")) {
		t.Error("a dangling link counts as inside")
	}
	if !e.r.allowed(filepath.Join(e.docs, "missing.stl")) {
		t.Error("a missing file in the docs folder counts as outside")
	}
	for name, content := range map[string]string{
		"import.scad":  "// dep: dangling.stl\n",
		"include.scad": "include <dangling.scad>\n",
	} {
		_, _, err := scadOf(e.r, t.Context(), e.write(name, content))
		renderError(t, err)
	}
}

func TestRenderFailureTTL(t *testing.T) {
	e := newRenderEnv(t, nil)
	res := e.write("broken.scad", "FAIL\n")
	_, _, _ = scadOf(e.r, t.Context(), res)
	_, _, _ = scadOf(e.r, t.Context(), res)
	if e.runs() != 1 {
		t.Fatalf("%d runs", e.runs())
	}
	e.r.failMu.Lock()
	for k, f := range e.r.failures {
		f.time = f.time.Add(-failureTTL - time.Second)
		e.r.failures[k] = f
	}
	e.r.failMu.Unlock()
	_, _, _ = scadOf(e.r, t.Context(), res)
	if e.runs() != 2 {
		t.Errorf("%d runs after the TTL, want 2", e.runs())
	}
}

func renderError(t *testing.T, err error) *RenderError {
	t.Helper()
	var failure *RenderError
	if !errors.As(err, &failure) {
		t.Fatalf("got %v, want a RenderError", err)
	}
	return failure
}

func TestRenderSCADAndCache(t *testing.T) {
	e := newRenderEnv(t, nil)
	res := e.write("parts/holder.scad", "cube(1);\n")

	stl, key, err := scadOf(e.r, t.Context(), res)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(stl, []byte("solid")) || key == "" {
		t.Fatalf("stl %q, key %q", stl, key)
	}
	stl2, key2, err := scadOf(e.r, t.Context(), res)
	if err != nil || key2 != key || !bytes.Equal(stl2, stl) || e.runs() != 1 {
		t.Fatalf("second call: key %q, %d runs, %v", key2, e.runs(), err)
	}

	// a new renderer (a restart) uses the cache in the state folder
	r2 := New(configuration.ModelsConfiguration{OpenSCAD: e.r.binary}, e.docs, filepath.Dir(e.r.dir))
	if _, key3, err := scadOf(r2, t.Context(), res); err != nil || key3 != key || e.runs() != 1 {
		t.Fatalf("after a restart: key %q, %d runs, %v", key3, e.runs(), err)
	}

	// a changed source renders again
	time.Sleep(10 * time.Millisecond)
	res = e.write("parts/holder.scad", "cube(2);\n")
	if _, key4, err := scadOf(e.r, t.Context(), res); err != nil || key4 == key || e.runs() != 2 {
		t.Fatalf("after a change: key %q, %d runs, %v", key4, e.runs(), err)
	}
}

func TestRenderSCADDependencyChange(t *testing.T) {
	e := newRenderEnv(t, nil)
	e.write("parts/lib.scad", "module x() {}\n")
	res := e.write("parts/holder.scad", "include <lib.scad>\n// dep: lib.scad\n// dep: ../missing.stl\nx();\n")

	_, key, err := scadOf(e.r, t.Context(), res)
	if err != nil {
		t.Fatal(err)
	}
	_, pngKey, err := e.r.PNG(t.Context(), res, 256)
	if err != nil || e.runs() != 1 {
		t.Fatalf("png: %d runs, %v", e.runs(), err)
	}

	// the included file changes: the source is the same, the render is not
	later := time.Now().Add(time.Minute)
	if err = os.Chtimes(filepath.Join(e.docs, "parts/lib.scad"), later, later); err != nil {
		t.Fatal(err)
	}
	_, key2, err := scadOf(e.r, t.Context(), res)
	if err != nil || key2 == key || e.runs() != 2 {
		t.Fatalf("after the dependency changed: key %q (was %q), %d runs, %v", key2, key, e.runs(), err)
	}
	if _, pngKey2, err := e.r.PNG(t.Context(), res, 256); err != nil || pngKey2 == pngKey {
		t.Fatalf("thumbnail after the dependency changed: key %q, %v", pngKey2, err)
	}
	// the renders of the old dependency are gone
	if _, err = os.Stat(filepath.Join(e.r.dir, key+".stl")); !os.IsNotExist(err) {
		t.Errorf("old render still cached: %v", err)
	}

	// a missing file that is added renders again
	e.write("missing.stl", "solid x\nendsolid x\n")
	if _, key3, err := scadOf(e.r, t.Context(), res); err != nil || key3 == key2 || e.runs() != 3 {
		t.Fatalf("after adding the missing file: %d runs, %v", e.runs(), err)
	}
}

func TestRenderSCADFailure(t *testing.T) {
	e := newRenderEnv(t, nil)
	res := e.write("broken.scad", "FAIL\n")

	_, _, err := scadOf(e.r, t.Context(), res)
	failure := renderError(t, err)
	if failure.Timeout || !strings.Contains(failure.Message, "syntax error in file broken.scad, line 1") {
		t.Errorf("message %q", failure.Message)
	}
	for _, hidden := range []string{e.docs, "Geometries", "secret"} {
		if strings.Contains(failure.Message, hidden) {
			t.Errorf("message %q contains %q", failure.Message, hidden)
		}
	}
	// the failure is remembered until the tree changes
	_, _, err = scadOf(e.r, t.Context(), res)
	renderError(t, err)
	if _, _, err = e.r.PNG(t.Context(), res, 256); err == nil || e.runs() != 1 {
		t.Fatalf("%d runs, %v", e.runs(), err)
	}
	e.r.TreeChanged(&wiki.Section{Resources: []*wiki.Resource{res}})
	_, _, _ = scadOf(e.r, t.Context(), res)
	if e.runs() != 2 {
		t.Errorf("%d runs after a tree change, want 2", e.runs())
	}
}

func TestRenderSCADTimeout(t *testing.T) {
	e := newRenderEnv(t, func(c *configuration.ModelsConfiguration) { c.Timeout = 200 * time.Millisecond })
	res := e.write("slow.scad", "SLEEP\n")
	start := time.Now()
	_, _, err := scadOf(e.r, t.Context(), res)
	if failure := renderError(t, err); !failure.Timeout || !strings.Contains(failure.Message, "200ms") {
		t.Errorf("failure %+v", failure)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("the timeout took %s: openscad was not killed", d)
	}
	// timeouts are not remembered
	_, _, _ = scadOf(e.r, t.Context(), res)
	if e.runs() != 2 {
		t.Errorf("%d runs, want 2", e.runs())
	}
}

func TestRenderSingleflight(t *testing.T) {
	e := newRenderEnv(t, nil)
	res := e.write("shared.scad", "SLOW\n")
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if _, _, err := e.r.PNG(t.Context(), res, 512); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if e.runs() != 1 {
		t.Errorf("%d runs for 5 requests, want 1", e.runs())
	}
}

func TestRenderConcurrencyLimit(t *testing.T) {
	e := newRenderEnv(t, func(c *configuration.ModelsConfiguration) { c.MaxConcurrent = 1 })
	var wg sync.WaitGroup
	for _, name := range []string{"a.scad", "b.scad", "c.scad"} {
		res := e.write(name, "SLOW\n")
		wg.Go(func() {
			if _, _, err := scadOf(e.r, t.Context(), res); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	data, _ := os.ReadFile(e.log)
	if got := strings.Fields(string(data)); strings.Join(got, " ") != "start end start end start end" {
		t.Errorf("runs overlapped: %v", got)
	}
}

func TestRenderCancelledWhileWaiting(t *testing.T) {
	e := newRenderEnv(t, func(c *configuration.ModelsConfiguration) { c.MaxConcurrent = 1 })
	busy := e.write("busy.scad", "SLOW\n")
	waiting := e.write("waiting.scad", "cube(1);\n")
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, _ = scadOf(e.r, t.Context(), busy)
	}()
	time.Sleep(50 * time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, _, err := scadOf(e.r, ctx, waiting); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("got %v, want the context error", err)
	}
	<-done
	// the cancelled render does not run later
	time.Sleep(100 * time.Millisecond)
	if e.runs() != 1 {
		t.Errorf("%d runs, want 1", e.runs())
	}
}

// an include of a missing file is no error: openscad only warns, and it may be commented out.
// Adding the file renders again.
func TestRenderMissingInclude(t *testing.T) {
	e := newRenderEnv(t, nil)
	for name, content := range map[string]string{
		"commented.scad": "// include <old.scad>\ncube(1);\n",
		"real.scad":      "include <parts/new.scad>\ncube(1);\n",
	} {
		res := e.write(name, content)
		_, key, err := scadOf(e.r, t.Context(), res)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if name == "real.scad" {
			e.write("parts/new.scad", "module n() {}\n")
			if _, key2, err := scadOf(e.r, t.Context(), res); err != nil || key2 == key {
				t.Errorf("after adding the include: key %q (was %q), %v", key2, key, err)
			}
		}
	}
	if e.runs() != 3 {
		t.Errorf("%d runs, want 3", e.runs())
	}
}

func TestRenderSCADOutsideTheDocsFolder(t *testing.T) {
	e := newRenderEnv(t, nil)
	outside := filepath.Join(filepath.Dir(e.docs), "secret.scad")
	if err := os.WriteFile(outside, []byte("module s() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(e.docs, "link.scad")); err != nil {
		t.Fatal(err)
	}

	for name, content := range map[string]string{
		// include and use are checked before openscad runs
		"include-absolute.scad": "include <" + outside + ">\n",
		"use-relative.scad":     "use <../secret.scad>\n",
		"include-link.scad":     "include <link.scad>\n",
		// a commented-out include of an existing outside file is refused too (fail closed)
		"include-commented.scad": "// include <../secret.scad>\ncube(1);\n",
		"include-nested.scad":    "include <nested/inner.scad>\n",
		// "//" in a string must not hide the include from the check
		"include-after-string.scad": "x = \"//\"; include <../secret.scad>\n",
	} {
		res := e.write(name, content)
		e.write("nested/inner.scad", "/* include <ok.scad> is a comment */ use <../../secret.scad>\n")
		_, _, err := scadOf(e.r, t.Context(), res)
		if msg := renderError(t, err).Message; !strings.Contains(msg, "outside the docs folder") {
			t.Errorf("%s: message %q", name, msg)
		}
	}
	if e.runs() != 0 {
		t.Errorf("openscad ran %d times for refused files", e.runs())
	}

	// import() and surface() are checked in the dependencies after the render
	for name, dep := range map[string]string{
		"import-absolute.scad": "/etc/hostname",
		"import-relative.scad": "../secret.scad",
		"import-link.scad":     "link.scad",
	} {
		res := e.write(name, "// dep: "+dep+"\n")
		_, _, err := scadOf(e.r, t.Context(), res)
		if msg := renderError(t, err).Message; !strings.Contains(msg, "outside the docs folder") {
			t.Errorf("%s: message %q", name, msg)
		}
		if _, err = os.Stat(filepath.Join(e.r.dir, sourceKey(res)+".deps")); !os.IsNotExist(err) {
			t.Errorf("%s: the refused render was cached", name)
		}
	}

	// the .scad file itself may not be a link out of the docs folder
	if _, _, err := scadOf(e.r, t.Context(), e.resource("link.scad")); !strings.Contains(renderError(t, err).Message, "outside") {
		t.Errorf("linked source: %v", err)
	}
}

func TestRenderLibraryPaths(t *testing.T) {
	lib := t.TempDir()
	if err := os.WriteFile(filepath.Join(lib, "gears.scad"), []byte("module gear() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e := newRenderEnv(t, func(c *configuration.ModelsConfiguration) { c.LibraryPaths = []string{lib} })
	res := e.write("gear.scad", "use <gears.scad>\n// dep: "+filepath.Join(lib, "gears.scad")+"\ngear();\n")
	if _, _, err := scadOf(e.r, t.Context(), res); err != nil {
		t.Fatal(err)
	}
	if env := strings.Join(e.r.environment("/h", "/t"), "\n"); !strings.Contains(env, "OPENSCADPATH="+e.r.libraryPaths[0]) || !e.r.allowed(filepath.Join(lib, "gears.scad")) {
		t.Errorf("environment %s", env)
	}
}

func TestEnvironmentHasNoServerVariables(t *testing.T) {
	t.Setenv("MKDOCSREST_AUTH_SECRET_KEY", "secret")
	e := newRenderEnv(t, nil)
	for _, v := range e.r.environment("/h", "/t") {
		if strings.Contains(v, "secret") {
			t.Errorf("environment has %s", v)
		}
	}
}

func TestRenderSTLThumbnails(t *testing.T) {
	e := newRenderEnv(t, nil)
	res := e.write("parts/box.stl", string(binarySTL(cubeTriangles(20))))
	keys := map[string]bool{}
	for _, size := range []int{256, 512} {
		data, key, err := e.r.PNG(t.Context(), res, size)
		if err != nil {
			t.Fatal(err)
		}
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		if b := img.Bounds(); max(b.Dx(), b.Dy()) != size {
			t.Errorf("size %d: %dx%d", size, b.Dx(), b.Dy())
		}
		if _, err = os.Stat(filepath.Join(e.r.dir, key+".png")); err != nil {
			t.Errorf("size %d not cached: %v", size, err)
		}
		keys[key] = true
	}
	if len(keys) != 2 {
		t.Errorf("sizes share a cache entry: %v", keys)
	}
	if e.runs() != 0 {
		t.Errorf("openscad ran for an STL thumbnail")
	}

	bad := e.write("bad.stl", "not a model")
	if _, _, err := e.r.PNG(t.Context(), bad, 256); !strings.Contains(renderError(t, err).Message, "not an STL") {
		t.Errorf("bad STL: %v", err)
	}

	// the tree no longer has the model: its renders are removed
	e.r.TreeChanged(&wiki.Section{})
	if entries, _ := os.ReadDir(e.r.dir); len(entries) != 0 {
		t.Errorf("renders left after pruning: %v", entries)
	}
}

func TestRendererSettings(t *testing.T) {
	off := New(configuration.ModelsConfiguration{Disabled: true, OpenSCAD: "/bin/sh"}, t.TempDir(), t.TempDir())
	if off.Previews() != (wiki.ModelPreviews{}) {
		t.Errorf("disabled: %+v", off.Previews())
	}
	res := &wiki.Resource{MimeType: wiki.MimeTypeSTL}
	if _, _, err := off.PNG(t.Context(), res, 256); !errors.Is(err, ErrUnavailable) {
		t.Errorf("disabled thumbnail: %v", err)
	}

	missing := New(configuration.ModelsConfiguration{OpenSCAD: "/nonexistent/openscad"}, t.TempDir(), t.TempDir())
	if p := missing.Previews(); !p.Thumbnails || p.OpenSCAD {
		t.Errorf("missing binary: %+v", p)
	}
	if _, _, err := scadOf(missing, t.Context(), &wiki.Resource{MimeType: wiki.MimeTypeOpenSCAD}); !errors.Is(err, ErrUnavailable) {
		t.Errorf("missing binary: %v", err)
	}
}

func TestReadDeps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "deps.d")
	content := "/tmp/out dir/model.stl: \\\n\t/docs/sub\\ dir/b\\ c.scad \\\n\ta.scad\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	deps, err := readDeps(path, "/docs/parts")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(deps, "|") != "/docs/sub dir/b c.scad|/docs/parts/a.scad" {
		t.Errorf("deps %q", deps)
	}
}

// TestRealOpenSCAD renders with the installed openscad, if there is one
func TestRealOpenSCAD(t *testing.T) {
	binary, err := exec.LookPath("openscad")
	if err != nil {
		t.Skip("openscad is not installed")
	}
	base := t.TempDir()
	docs := filepath.Join(base, "docs")
	e := &renderEnv{t: t, docs: docs, r: New(configuration.ModelsConfiguration{OpenSCAD: binary}, docs, filepath.Join(base, "state"))}
	e.write("parts/lib.scad", "module peg() { cylinder(h = 10, r = 2, $fn = 24); }\n")
	res := e.write("parts/holder.scad", "include <lib.scad>\ndifference() { cube([20, 10, 4]); translate([5, 5, -1]) cylinder(h = 6, r = 2); }\ntranslate([15, 5, 4]) peg();\n")

	stl, key, err := scadOf(e.r, t.Context(), res)
	if err != nil {
		t.Fatal(err)
	}
	if tris, err := parseBytes(stl); err != nil || len(tris) < 12 {
		t.Fatalf("%d triangles, %v", len(tris), err)
	}
	if _, _, err = e.r.PNG(t.Context(), res, 256); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Minute)
	if err = os.Chtimes(filepath.Join(docs, "parts/lib.scad"), later, later); err != nil {
		t.Fatal(err)
	}
	if _, key2, err := scadOf(e.r, t.Context(), res); err != nil || key2 == key {
		t.Errorf("after changing the include: key %q, %v", key2, err)
	}

	broken := e.write("broken.scad", "cube(;\n")
	_, _, err = scadOf(e.r, t.Context(), broken)
	if msg := renderError(t, err).Message; !strings.Contains(msg, "broken.scad") || strings.Contains(msg, docs) {
		t.Errorf("message %q", msg)
	}

	escape := e.write("escape.scad", "import(\"/etc/hostname.stl\");\ncube(1);\n")
	_, _, err = scadOf(e.r, t.Context(), escape)
	if msg := renderError(t, err).Message; !strings.Contains(msg, "outside the docs folder") {
		t.Errorf("import outside: %q", msg)
	}
}
