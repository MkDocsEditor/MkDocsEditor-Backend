// Package modelrender renders the 3D models of the wiki: .scad files to STL with the OpenSCAD
// command line, and STL to PNG stills for thumbnails. Renders are cached in the state folder.
// See docs/models.md.
package modelrender

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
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
)

// ErrUnavailable is returned for resources that this server does not render: no model, or
// rendering is off
var ErrUnavailable = errors.New("this file is not rendered")

// Renderer renders and caches models
type Renderer struct {
	previews wiki.ModelPreviews

	// binary is the absolute path of openscad, shell the absolute path of sh for the memory
	// limit ("" without a limit)
	binary         string
	shell          string
	memoryLimitKiB int
	timeout        time.Duration
	// root is the docs folder, realRoot the same with symbolic links resolved
	root     string
	realRoot string
	// libraryPaths are the folders outside the docs folder that .scad files may use, resolved
	libraryPaths []string
	// dir is the cache folder
	dir   string
	slots chan struct{}

	stlFlights flightGroup[stlResult]
	pngFlights flightGroup[[]byte]

	// failures are the render errors per source version, until the next tree change. A
	// broken model is not rendered again on every request, and a change to any file of the
	// wiki (also a missing file that was added) tries again.
	failMu   sync.Mutex
	failures map[string]*RenderError
}

type stlResult struct {
	data []byte
	// key names this version of the render: the source and its dependencies
	key string
}

// New creates a Renderer. It checks for the openscad binary and logs what is rendered.
func New(conf configuration.ModelsConfiguration, docsRoot, stateDir string) *Renderer {
	r := &Renderer{
		root:     filepath.Clean(docsRoot),
		realRoot: resolve(docsRoot),
		dir:      filepath.Join(stateDir, cacheDir),
		timeout:  conf.Timeout,
		failures: map[string]*RenderError{},
	}
	if r.timeout <= 0 {
		r.timeout = defaultTimeout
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
		if abs, err := filepath.Abs(p); err == nil {
			r.libraryPaths = append(r.libraryPaths, resolve(abs))
		}
	}
	// the libraries that come with OpenSCAD (MCAD), public files
	if bundled := resolve(filepath.Join(filepath.Dir(resolve(binary)), "..", "share", "openscad", "libraries")); isDir(bundled) {
		r.libraryPaths = append(r.libraryPaths, bundled)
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

// SCAD returns the STL render of a .scad resource and a key that changes with every version of
// the file and of the files it uses
func (r *Renderer) SCAD(ctx context.Context, res *wiki.Resource) ([]byte, string, error) {
	if res.MimeType != wiki.MimeTypeOpenSCAD || !r.previews.OpenSCAD {
		return nil, "", ErrUnavailable
	}
	s, err := r.scad(ctx, res)
	return s.data, s.key, err
}

// PNG returns the thumbnail of a model, a PNG whose longer side is size pixels, and a key that
// changes with every version of the model
func (r *Renderer) PNG(ctx context.Context, res *wiki.Resource, size int) ([]byte, string, error) {
	if !wiki.IsModel(res.MimeType) || !r.previews.HasThumbnail(res.MimeType) {
		return nil, "", ErrUnavailable
	}
	var key string
	var stl []byte
	if res.MimeType == wiki.MimeTypeOpenSCAD {
		// a cached thumbnail does not need the STL
		if scadKey, ok := r.cachedSCADKey(sourceKey(res)); ok {
			key = scadKey + "-" + strconv.Itoa(size)
			if data, err := os.ReadFile(filepath.Join(r.dir, key+".png")); err == nil {
				return data, key, nil
			}
		}
		s, err := r.scad(ctx, res)
		if err != nil {
			return nil, "", err
		}
		key, stl = s.key, s.data
	} else {
		key = sourceKey(res)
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
		png, err := makePNG(res.Path, stl, size)
		var failure *RenderError
		if errors.As(err, &failure) {
			r.remember(key, failure)
		}
		if err != nil {
			return nil, err
		}
		r.store(file, png)
		return png, nil
	})
	return data, key, err
}

// scad returns the STL of a .scad file, from the cache or rendered
func (r *Renderer) scad(ctx context.Context, res *wiki.Resource) (stlResult, error) {
	src := sourceKey(res)
	if s, ok := r.cachedSCAD(src); ok {
		return s, nil
	}
	if failure := r.failure(src); failure != nil {
		return stlResult{}, failure
	}
	return r.stlFlights.do(ctx, src, func(ctx context.Context) (stlResult, error) {
		if err := r.acquire(ctx); err != nil {
			return stlResult{}, err
		}
		defer r.release()
		// a request that waited for the slot may find the render of the request before it
		if s, ok := r.cachedSCAD(src); ok {
			return s, nil
		}
		s, err := r.renderSCAD(ctx, res, src)
		var failure *RenderError
		if errors.As(err, &failure) && !failure.Timeout {
			// timeouts depend on the load too, so they are tried again
			r.remember(src, failure)
		}
		return s, err
	})
}

// renderSCAD runs openscad and caches the result
func (r *Renderer) renderSCAD(ctx context.Context, res *wiki.Resource, src string) (stlResult, error) {
	if !r.allowed(res.Path) {
		return stlResult{}, &RenderError{Message: "the file is outside the docs folder"}
	}
	if err := os.MkdirAll(r.dir, 0o750); err != nil {
		return stlResult{}, err
	}
	tmp, err := os.MkdirTemp(r.dir, ".render-")
	if err != nil {
		return stlResult{}, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	data, deps, err := r.runSCAD(ctx, res.Path, tmp)
	if err != nil {
		return stlResult{}, err
	}
	key := src + "-" + depsKey(deps)
	manifest, err := json.Marshal(scadManifest{Deps: deps})
	if err == nil {
		// older renders of this version of the source are stale
		r.removeMatching(func(name string) bool { return strings.HasPrefix(name, src+"-") })
		r.store(filepath.Join(r.dir, key+".stl"), data)
		r.store(filepath.Join(r.dir, src+".deps"), manifest)
	}
	return stlResult{data: data, key: key}, nil
}

// scadManifest is the content of <source key>.deps: the files the last render read
type scadManifest struct {
	Deps []string `json:"deps"`
}

// cachedSCAD finds the render of the current version of a .scad file and of the files it read
func (r *Renderer) cachedSCAD(src string) (stlResult, bool) {
	key, ok := r.cachedSCADKey(src)
	if !ok {
		return stlResult{}, false
	}
	stl, err := os.ReadFile(filepath.Join(r.dir, key+".stl"))
	if err != nil {
		return stlResult{}, false
	}
	return stlResult{data: stl, key: key}, true
}

// cachedSCADKey is the key of the cached render of the current version of a .scad file and of
// the files it read, if there is one
func (r *Renderer) cachedSCADKey(src string) (string, bool) {
	data, err := os.ReadFile(filepath.Join(r.dir, src+".deps"))
	if err != nil {
		return "", false
	}
	var m scadManifest
	if json.Unmarshal(data, &m) != nil {
		return "", false
	}
	key := src + "-" + depsKey(m.Deps)
	if _, err = os.Stat(filepath.Join(r.dir, key+".stl")); err != nil {
		return "", false
	}
	return key, true
}

// sourceKey names a version of a model file: its path, size and modification time
func sourceKey(res *wiki.Resource) string {
	return hash(fmt.Sprintf("%s|%d|%d", res.RelPath, res.Filesize, res.ModTime.UnixNano()))
}

// depsKey names the versions of the files a render read: their paths, sizes and modification
// times. A missing file counts too, so adding it renders again.
func depsKey(deps []string) string {
	sorted := slices.Clone(deps)
	slices.Sort(sorted)
	var b strings.Builder
	for _, d := range sorted {
		if info, err := os.Stat(d); err == nil {
			fmt.Fprintf(&b, "%s|%d|%d\n", d, info.Size(), info.ModTime().UnixNano())
		} else {
			fmt.Fprintf(&b, "%s|-\n", d)
		}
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

	keep := map[string]bool{}
	for s := range root.Walk() {
		for _, res := range s.Resources {
			if wiki.IsModel(res.MimeType) {
				keep[sourceKey(res)] = true
			}
		}
	}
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
	return r.failures[key]
}

func (r *Renderer) remember(key string, failure *RenderError) {
	r.failMu.Lock()
	defer r.failMu.Unlock()
	r.failures[key] = failure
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

// makePNG draws the thumbnail of an STL file, or of stl when it is not nil. Problems of the
// model are *RenderError.
func makePNG(path string, stl []byte, size int) ([]byte, error) {
	if stl == nil {
		info, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		if info.Size() > maxModelBytes {
			return nil, &RenderError{Message: fmt.Sprintf("the model has more than %d MiB", maxModelBytes>>20)}
		}
		if stl, err = os.ReadFile(path); err != nil {
			return nil, err
		}
	}
	tris, err := parseSTL(stl)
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
