// Package modelrender renders the 3D models of the wiki: .scad files to STL with the OpenSCAD
// command line, and STL to PNG stills for thumbnails. Renders are cached in the state folder.
// See docs/models.md.
package modelrender

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/configuration"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
	"github.com/OneOfOne/xxhash"
)

const (
	// cacheDir is the folder of the renders in the state folder
	cacheDir = "models"

	defaultBinary        = "openscad"
	defaultTimeout       = 60 * time.Second
	defaultMaxConcurrent = 2
	defaultMemoryLimit   = 2048

	// failureTTL is how long a failed render is remembered at most
	failureTTL = 10 * time.Minute

	// rebuildDelay collects the stale revisions of several requests into one tree rebuild
	rebuildDelay = 200 * time.Millisecond
	// maxStaleSeen limits the remembered stale revisions
	maxStaleSeen = 10000

	// maxScanBytes is the largest .scad file whose includes the revision follows
	maxScanBytes = 4 << 20
)

// ErrUnavailable is returned for resources that this server does not render: no model, or
// rendering is off
var ErrUnavailable = errors.New("this file is not rendered")

// Renderer renders and caches models
type Renderer struct {
	previews wiki.ModelPreviews

	// binary is the absolute path of openscad, shell the absolute path of sh for the limits
	// ("" without limits)
	binary         string
	shell          string
	memoryLimitKiB int
	maxModelBytes  int64
	timeout        time.Duration
	// root is the absolute docs folder, realRoot the same with symbolic links resolved
	root     string
	realRoot string
	// libraryPaths are the folders outside the docs folder that .scad files may use, resolved
	libraryPaths []string
	// dir is the absolute cache folder
	dir   string
	slots chan struct{}

	stlFlights flightGroup[Model]
	pngFlights flightGroup[[]byte]

	// failures are the render errors per source version, until the next tree change or for
	// failureTTL. A broken model is not rendered again on every request, and a change to any
	// file of the wiki (also a missing file that was added) tries again; a change in a library
	// folder after failureTTL.
	failMu   sync.Mutex
	failures map[string]failure

	// revisions are the files whose versions make the revision of each .scad version (source
	// key), see Revision. revGen counts the renders that change them, so a revision computed
	// during a render is not cached.
	revMu     sync.Mutex
	revisions map[string]revision
	revGen    uint64
	// lastDeps are the files of the last successful render per .scad file (path), across
	// versions of the file: a version that does not render yet still counts its imports
	lastDeps map[string][]string

	// rebuild rebuilds the tree, see CheckRevision. staleSeen are the resource versions
	// (source key) and render keys it was called for, staleTimer the pending call.
	staleMu    sync.Mutex
	rebuild    func()
	staleSeen  map[string]string
	staleTimer *time.Timer
	closed     bool
}

// revision is the cached revision of a .scad version: the files of the last render and of the
// include check, and depsKey of them when they were found
type revision struct {
	deps []string
	key  string
}

type failure struct {
	err  *RenderError
	time time.Time
}

// Model is the STL render of a .scad file
type Model struct {
	// Path is the cached render. It is "" for a render that could not be cached, then Data
	// has it.
	Path string
	Data []byte
	// Key names this version of the render: the source and the files it read
	Key string
}

// New creates a Renderer. It checks for the openscad binary and logs what is rendered.
func New(conf configuration.ModelsConfiguration, docsRoot, stateDir string) *Renderer {
	root, err := filepath.Abs(docsRoot)
	if err != nil {
		root = filepath.Clean(docsRoot)
	}
	state, err := filepath.Abs(stateDir)
	if err != nil {
		state = filepath.Clean(stateDir)
	}
	r := &Renderer{
		root:          root,
		dir:           filepath.Join(state, cacheDir),
		timeout:       conf.Timeout,
		maxModelBytes: conf.MaxModelBytes,
		failures:      map[string]failure{},
		revisions:     map[string]revision{},
		lastDeps:      map[string][]string{},
		staleSeen:     map[string]string{},
	}
	if real, ok := resolve(root); ok {
		r.realRoot = real
	} else {
		r.realRoot = root
	}
	if r.timeout <= 0 {
		r.timeout = defaultTimeout
	}
	if r.maxModelBytes <= 0 {
		r.maxModelBytes = defaultMaxModelBytes
	}
	maxConcurrent := conf.MaxConcurrent
	if maxConcurrent <= 0 {
		maxConcurrent = defaultMaxConcurrent
	}
	r.slots = make(chan struct{}, maxConcurrent)
	r.removeTemporaryFolders()

	if conf.Disabled {
		log.Printf("Model rendering is off (server.models.disabled): no .scad renders and no model thumbnails")
		return r
	}
	r.previews.Thumbnails = true

	name := conf.OpenSCAD
	if name == "" {
		name = defaultBinary
	}
	binary, err := exec.LookPath(name)
	if err == nil {
		binary, err = filepath.Abs(binary)
	}
	if err != nil {
		log.Printf("OpenSCAD not found (%v): .scad files are not rendered, STL thumbnails still work", err)
		return r
	}
	r.binary = binary
	r.previews.OpenSCAD = true

	for _, p := range conf.LibraryPaths {
		if real, ok := resolve(p); ok {
			r.libraryPaths = append(r.libraryPaths, real)
		}
	}
	// the libraries that come with OpenSCAD (MCAD), public files
	if real, ok := resolve(binary); ok {
		if bundled, ok := resolve(filepath.Join(filepath.Dir(real), "..", "share", "openscad", "libraries")); ok && isDir(bundled) {
			r.libraryPaths = append(r.libraryPaths, bundled)
		}
	}

	memoryLimit := conf.MemoryLimit
	if memoryLimit == 0 {
		memoryLimit = defaultMemoryLimit
	}
	if memoryLimit > 0 {
		if shell, err := exec.LookPath("sh"); err == nil {
			r.shell = shell
			r.memoryLimitKiB = memoryLimit * 1024
		} else {
			log.Printf("No sh found (%v): openscad runs without a memory limit", err)
		}
	}
	log.Printf("Rendering .scad files with %s (timeout %s, %d at a time)", binary, r.timeout, maxConcurrent)
	return r
}

// Previews says which model features work
func (r *Renderer) Previews() wiki.ModelPreviews {
	return r.previews
}

// SCAD returns the STL render of a .scad resource
func (r *Renderer) SCAD(ctx context.Context, res *wiki.Resource) (Model, error) {
	if res.MimeType != wiki.MimeTypeOpenSCAD || !r.previews.OpenSCAD {
		return Model{}, ErrUnavailable
	}
	return r.scad(ctx, res)
}

// PNG returns the thumbnail of a model, a PNG whose longer side is size pixels, and a key that
// changes with every version of the model
func (r *Renderer) PNG(ctx context.Context, res *wiki.Resource, size int) ([]byte, string, error) {
	if !wiki.IsModel(res.MimeType) || !r.previews.HasThumbnail(res.MimeType) {
		return nil, "", ErrUnavailable
	}
	var key string
	var model Model
	if res.MimeType == wiki.MimeTypeOpenSCAD {
		// a cached thumbnail does not need the STL
		if scadKey, ok := r.cachedSCADKey(sourceKey(res)); ok {
			key = scadKey + "-" + strconv.Itoa(size)
			if data, err := os.ReadFile(filepath.Join(r.dir, key+".png")); err == nil {
				return data, key, nil
			}
		}
		var err error
		if model, err = r.scad(ctx, res); err != nil {
			return nil, "", err
		}
		key = model.Key
	} else {
		key = sourceKey(res)
		model.Path = res.Path
	}
	key += "-" + strconv.Itoa(size)
	file := filepath.Join(r.dir, key+".png")
	if data, err := os.ReadFile(file); err == nil {
		return data, key, nil
	}
	if failure := r.failure(key); failure != nil {
		return nil, "", failure
	}
	data, err := r.pngFlights.do(ctx, key, func(ctx context.Context) ([]byte, error) {
		if err := r.acquire(ctx); err != nil {
			return nil, err
		}
		defer r.release()
		png, err := r.makePNG(model, size)
		var failure *RenderError
		if errors.As(err, &failure) {
			r.remember(key, failure)
		}
		if err != nil {
			return nil, err
		}
		if model.Path != "" {
			// a render that could not be cached gets no cached thumbnail either
			r.store(file, png)
		}
		return png, nil
	})
	return data, key, err
}

// scad returns the STL of a .scad file, from the cache or rendered
func (r *Renderer) scad(ctx context.Context, res *wiki.Resource) (Model, error) {
	src := sourceKey(res)
	if m, ok := r.cachedSCAD(src); ok {
		return m, nil
	}
	if failure := r.failure(src); failure != nil {
		return Model{}, failure
	}
	return r.stlFlights.do(ctx, src, func(ctx context.Context) (Model, error) {
		if err := r.acquire(ctx); err != nil {
			return Model{}, err
		}
		defer r.release()
		// a request that waited for the slot may find the render of the request before it
		if m, ok := r.cachedSCAD(src); ok {
			return m, nil
		}
		m, err := r.renderSCAD(ctx, res, src)
		var failure *RenderError
		if errors.As(err, &failure) && !failure.Timeout {
			// timeouts depend on the load too, so they are tried again
			r.remember(src, failure)
		}
		return m, err
	})
}

// renderSCAD runs openscad and caches the result
func (r *Renderer) renderSCAD(ctx context.Context, res *wiki.Resource, src string) (Model, error) {
	path, err := filepath.Abs(res.Path)
	if err != nil {
		return Model{}, err
	}
	if !r.allowed(path) {
		return Model{}, &RenderError{Message: "the file is outside the docs folder"}
	}
	if err = os.MkdirAll(r.dir, 0o750); err != nil {
		return Model{}, err
	}
	tmp, err := os.MkdirTemp(r.dir, ".render-")
	if err != nil {
		return Model{}, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	out, err := r.runSCAD(ctx, path, tmp, r.manifest(src).Deps)
	if err != nil {
		return Model{}, err
	}
	key := src + "-" + depsKey(out.deps)
	if !out.stable {
		// a file changed during the render: the render may show the old version, so it is
		// served once and rendered again on the next request
		data, err := os.ReadFile(out.stl)
		return Model{Data: data, Key: key}, err
	}
	manifest, err := json.Marshal(scadManifest{Deps: out.deps})
	if err != nil {
		return Model{}, err
	}
	// older renders of this version of the source are stale
	r.removeMatching(func(name string) bool { return strings.HasPrefix(name, src+"-") })
	cached := filepath.Join(r.dir, key+".stl")
	if err = os.Rename(out.stl, cached); err != nil {
		log.Printf("Unable to cache the model render %s: %v", filepath.Base(cached), err)
		data, err := os.ReadFile(out.stl)
		return Model{Data: data, Key: key}, err
	}
	r.store(filepath.Join(r.dir, src+".deps"), manifest)
	// the render may have found files the include check does not see (import(), surface())
	r.revMu.Lock()
	r.revGen++
	delete(r.revisions, src)
	r.lastDeps[res.Path] = out.deps
	r.revMu.Unlock()
	return Model{Path: cached, Key: key}, nil
}

// Revision names the version of a model resource: the ETag of GET /resource/{id}/model/
// without quotes, "" for resources without a model. It changes whenever the model or its
// thumbnail would change. Of an .stl file, it is the source key. Of a .scad file, it is the
// source key and depsKey of the files of the last render and those the include check finds
// now, so it equals the key of the render when the files are the same (always after a render,
// usually before the first one too). The files are cached per source version, so a call stats
// them and only reads files when one of them changed. The tree calls it on every build.
func (r *Renderer) Revision(res *wiki.Resource) string {
	switch {
	case res.MimeType == wiki.MimeTypeSTL:
		return sourceKey(res)
	case res.MimeType == wiki.MimeTypeOpenSCAD && r.previews.OpenSCAD:
		return r.scadRevision(res)
	}
	return ""
}

func (r *Renderer) scadRevision(res *wiki.Resource) string {
	src := sourceKey(res)
	r.revMu.Lock()
	cached, ok := r.revisions[src]
	gen := r.revGen
	r.revMu.Unlock()
	if ok {
		if key := depsKey(cached.deps); key == cached.key {
			return src + "-" + key
		}
	}
	// first call or a file changed: it may include other files now
	deps := r.revisionDeps(res, src)
	key := depsKey(deps)
	r.revMu.Lock()
	if r.revGen == gen {
		r.revisions[src] = revision{deps: deps, key: key}
	}
	r.revMu.Unlock()
	return src + "-" + key
}

// OnStaleRevision sets the function that rebuilds the tree when a model answer is newer than
// the modelRevision of the tree, see CheckRevision. It is called on its own goroutine.
func (r *Renderer) OnStaleRevision(rebuild func()) {
	r.staleMu.Lock()
	defer r.staleMu.Unlock()
	r.rebuild = rebuild
}

// CheckRevision compares the key of a model answer (the ETag without quotes, of a thumbnail
// without the size) with the modelRevision of the resource in the tree. When they differ, the
// tree is behind: a render found files the include check does not see (import(), surface()),
// or a file outside the docs folder changed, which the file watcher does not see. Then it
// rebuilds the tree after rebuildDelay, so the tree and tree-changed carry the new revision.
// It does so once per resource version and key, so a revision that stays different (a render
// during a change) does not rebuild the tree on every request.
func (r *Renderer) CheckRevision(res *wiki.Resource, key string) {
	if res.ModelRevision == "" || key == res.ModelRevision {
		return
	}
	src := sourceKey(res)
	r.staleMu.Lock()
	defer r.staleMu.Unlock()
	if r.rebuild == nil || r.closed || r.staleSeen[src] == key {
		return
	}
	if len(r.staleSeen) >= maxStaleSeen {
		clear(r.staleSeen)
	}
	r.staleSeen[src] = key
	if r.staleTimer == nil {
		rebuild := r.rebuild
		r.staleTimer = time.AfterFunc(rebuildDelay, func() {
			r.staleMu.Lock()
			r.staleTimer = nil
			closed := r.closed
			r.staleMu.Unlock()
			if !closed {
				rebuild()
			}
		})
	}
}

// Close stops a pending tree rebuild of CheckRevision
func (r *Renderer) Close() {
	r.staleMu.Lock()
	defer r.staleMu.Unlock()
	r.closed = true
	if r.staleTimer != nil {
		r.staleTimer.Stop()
		r.staleTimer = nil
	}
}

// revisionDeps are the files that the next render of a .scad file is expected to read: those
// of the last render and those the include check finds now, sorted
func (r *Renderer) revisionDeps(res *wiki.Resource, src string) []string {
	deps := r.manifest(src).Deps
	r.revMu.Lock()
	if deps != nil {
		r.lastDeps[res.Path] = deps
	} else {
		// this version has not rendered (yet): the files of the last render of the file
		deps = slices.Clone(r.lastDeps[res.Path])
	}
	r.revMu.Unlock()
	if path, err := filepath.Abs(res.Path); err == nil && r.allowed(path) {
		// with a refused include, the files found before it still count. It runs during tree
		// builds, so it reads no huge files.
		scanned, _ := r.checkIncludes(path, maxScanBytes)
		deps = append(deps, scanned...)
	}
	return slices.Compact(slices.Sorted(slices.Values(deps)))
}

// scadManifest is the content of <source key>.deps: the files the last render read or looked
// for
type scadManifest struct {
	Deps []string `json:"deps"`
}

func (r *Renderer) manifest(src string) scadManifest {
	var m scadManifest
	if data, err := os.ReadFile(filepath.Join(r.dir, src+".deps")); err == nil {
		_ = json.Unmarshal(data, &m)
	}
	return m
}

// cachedSCAD finds the render of the current version of a .scad file and of the files it read
func (r *Renderer) cachedSCAD(src string) (Model, bool) {
	key, ok := r.cachedSCADKey(src)
	if !ok {
		return Model{}, false
	}
	return Model{Path: filepath.Join(r.dir, key+".stl"), Key: key}, true
}

// cachedSCADKey is the key of the cached render of the current version of a .scad file and of
// the files it read, if there is one
func (r *Renderer) cachedSCADKey(src string) (string, bool) {
	m := r.manifest(src)
	if m.Deps == nil {
		return "", false
	}
	key := src + "-" + depsKey(m.Deps)
	if _, err := os.Stat(filepath.Join(r.dir, key+".stl")); err != nil {
		return "", false
	}
	return key, true
}

// sourceKey names a version of a model file: its path, size and modification time
func sourceKey(res *wiki.Resource) string {
	return versionKey(res.RelPath, res.Filesize, res.ModTime)
}

func versionKey(relPath string, size int64, modTime time.Time) string {
	return hash(fmt.Sprintf("%s|%d|%d", relPath, size, modTime.UnixNano()))
}

// STLRevision is the Revision of an .stl file by its info on disk, which can be newer than the
// tree
func STLRevision(relPath string, info os.FileInfo) string {
	return versionKey(relPath, info.Size(), info.ModTime())
}

// depsKey names the versions of the files a render read: their paths, sizes and modification
// times. A missing file counts too, so adding it renders again. deps are sorted.
func depsKey(deps []string) string {
	var b strings.Builder
	for _, d := range deps {
		fmt.Fprintf(&b, "%s|%s\n", d, fileVersion(d))
	}
	return hash(b.String())
}

func hash(s string) string {
	return strconv.FormatUint(xxhash.ChecksumString64(s), 16)
}

// TreeChanged removes the renders of model versions that are no longer in the tree and
// forgets the failed renders, so they are tried again
func (r *Renderer) TreeChanged(root *wiki.Section) {
	r.failMu.Lock()
	clear(r.failures)
	r.failMu.Unlock()

	keep, paths := map[string]bool{}, map[string]bool{}
	for s := range root.Walk() {
		for _, res := range s.Resources {
			if wiki.IsModel(res.MimeType) {
				keep[sourceKey(res)] = true
				paths[res.Path] = true
			}
		}
	}
	r.revMu.Lock()
	maps.DeleteFunc(r.revisions, func(src string, _ revision) bool { return !keep[src] })
	maps.DeleteFunc(r.lastDeps, func(path string, _ []string) bool { return !paths[path] })
	r.revMu.Unlock()
	r.removeMatching(func(name string) bool {
		src, _, _ := strings.Cut(strings.TrimSuffix(name, filepath.Ext(name)), "-")
		return !keep[src]
	})
}

// removeMatching removes the cached renders whose name matches. Hidden files are temporary.
func (r *Renderer) removeMatching(match func(name string) bool) {
	entries, err := os.ReadDir(r.dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Printf("Unable to clean up the model renders: %v", err)
		}
		return
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || strings.HasPrefix(name, ".") || !match(name) {
			continue
		}
		if err = os.Remove(filepath.Join(r.dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Printf("Unable to remove the model render %s: %v", name, err)
		}
	}
}

// removeTemporaryFolders removes the work folders of renders that a crash left behind
func (r *Renderer) removeTemporaryFolders() {
	matches, _ := filepath.Glob(filepath.Join(r.dir, ".render-*"))
	for _, m := range matches {
		_ = os.RemoveAll(m)
	}
}

func (r *Renderer) store(path string, data []byte) {
	err := os.MkdirAll(filepath.Dir(path), 0o750)
	if err == nil {
		err = wiki.WriteFile(path, data)
	}
	if err != nil {
		// serving it matters more than caching it
		log.Printf("Unable to cache the model render %s: %v", filepath.Base(path), err)
	}
}

func (r *Renderer) failure(key string) *RenderError {
	r.failMu.Lock()
	defer r.failMu.Unlock()
	f, ok := r.failures[key]
	if !ok || time.Since(f.time) > failureTTL {
		return nil
	}
	return f.err
}

func (r *Renderer) remember(key string, err *RenderError) {
	r.failMu.Lock()
	defer r.failMu.Unlock()
	r.failures[key] = failure{err: err, time: time.Now()}
}

// acquire waits for one of the limited render slots
func (r *Renderer) acquire(ctx context.Context) error {
	select {
	case r.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Renderer) release() {
	<-r.slots
}

// makePNG draws the thumbnail of an STL file, or of m.Data without a path. Problems of the
// model are *RenderError.
func (r *Renderer) makePNG(m Model, size int) ([]byte, error) {
	var src io.Reader
	var n int64
	if m.Path != "" {
		f, err := os.Open(m.Path)
		if err != nil {
			return nil, err
		}
		defer func() { _ = f.Close() }()
		info, err := f.Stat()
		if err != nil {
			return nil, err
		}
		src, n = f, info.Size()
	} else {
		src, n = bytes.NewReader(m.Data), int64(len(m.Data))
	}
	if n > r.maxModelBytes {
		return nil, r.tooLargeError()
	}
	tris, err := parseSTL(src, n)
	if err != nil {
		return nil, &RenderError{Message: err.Error()}
	}
	png, err := renderPNG(tris, size)
	if errors.Is(err, errEmptyModel) || errors.Is(err, errInvalidSTL) {
		return nil, &RenderError{Message: err.Error()}
	}
	return png, err
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
