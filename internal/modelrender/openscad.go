package modelrender

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	// maxOutput is the part of the openscad output that is kept for error messages
	maxOutput = 64 << 10
	// maxMessageLines and maxMessageBytes limit the error message of a failed render
	maxMessageLines = 20
	maxMessageBytes = 2000
	// maxIncludes limits the files the include check reads
	maxIncludes = 1000
)

// renderOutput is a successful openscad run
type renderOutput struct {
	// stl is the path of the render in the work folder
	stl string
	// deps are the files the run read or looked for: the dependency file of openscad and the
	// files of the include check, also the candidates it did not find
	deps []string
	// stable is false when one of deps changed while openscad ran; the render must not be
	// cached then
	stable bool
}

// runSCAD renders a .scad file to STL with openscad in tmp. It fails with a *RenderError when
// openscad fails, takes too long, used files outside the allowed folders or wrote a too large
// model. path must be absolute. known are the files of the previous render of this source,
// whose versions are compared before and after the run like those of the include check.
func (r *Renderer) runSCAD(ctx context.Context, path, tmp string, known []string) (renderOutput, error) {
	scanned, err := r.checkIncludes(path, 0)
	if err != nil {
		return renderOutput{}, err
	}
	out := filepath.Join(tmp, "model.stl")
	depsFile := filepath.Join(tmp, "deps.d")
	home := filepath.Join(tmp, "home")
	if err = os.Mkdir(home, 0o700); err != nil {
		return renderOutput{}, err
	}
	before := map[string]string{}
	for _, f := range append(slices.Clone(known), scanned...) {
		before[f] = fileVersion(f)
	}
	start := time.Now()

	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	// every argument is an absolute path made by the server, so none starts with "-"
	args := []string{"-o", out, "-d", depsFile, path}
	name := r.binary
	if r.shell != "" {
		// ulimit applies to the shell, exec hands it to openscad. $0 is the address space in
		// KiB, $1 the file size in blocks of 512 bytes (POSIX; a shell that counts 1024 bytes
		// allows twice that, the size check after the run still applies).
		name = r.shell
		args = append([]string{"-c", `ulimit -v "$0" && ulimit -f "$1" && shift && exec "$@"`,
			strconv.Itoa(r.memoryLimitKiB), strconv.FormatInt(r.maxModelBytes/512+1, 10), r.binary}, args...)
	}
	// the binaries come from the configuration, the arguments are paths made by the server
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // see above
	killGroup(cmd)
	cmd.WaitDelay = 5 * time.Second
	cmd.Dir = filepath.Dir(path)
	cmd.Env = r.environment(home, tmp)
	output := &headBuffer{max: maxOutput}
	cmd.Stdout = output
	cmd.Stderr = output

	if err = cmd.Run(); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return renderOutput{}, &RenderError{Timeout: true, Message: fmt.Sprintf("rendering took longer than %s", r.timeout)}
		}
		if ctx.Err() != nil {
			return renderOutput{}, ctx.Err()
		}
		if size(out) >= r.maxModelBytes {
			// the file size limit stopped openscad
			return renderOutput{}, r.tooLargeError()
		}
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			return renderOutput{}, fmt.Errorf("unable to run openscad: %w", err)
		}
		return renderOutput{}, &RenderError{Message: r.cleanMessage(output.String(), tmp, exit.ExitCode())}
	}

	deps, err := readDeps(depsFile, cmd.Dir)
	if err != nil {
		return renderOutput{}, fmt.Errorf("unable to read the dependencies of %s: %w", path, err)
	}
	for _, d := range deps {
		if !r.allowed(d) {
			// without the path, it would show the server's file system
			return renderOutput{}, &RenderError{Message: "the model uses a file outside the docs folder"}
		}
	}
	switch n := size(out); {
	case n < 0:
		return renderOutput{}, fmt.Errorf("openscad wrote no render of %s", path)
	case n == 0:
		return renderOutput{}, &RenderError{Message: errEmptyModel.Error()}
	case n > r.maxModelBytes:
		return renderOutput{}, r.tooLargeError()
	}

	all := slices.Compact(slices.Sorted(slices.Values(append(deps, scanned...))))
	stable := true
	for _, f := range all {
		if v, ok := before[f]; ok {
			stable = stable && v == fileVersion(f)
		} else if info, err := os.Stat(f); err == nil && !info.ModTime().Before(start) {
			// a file only openscad knew about, changed since the run started
			stable = false
		}
	}
	return renderOutput{stl: out, deps: all, stable: stable}, nil
}

func (r *Renderer) tooLargeError() *RenderError {
	return &RenderError{Message: fmt.Sprintf("the model has more than %d MiB", r.maxModelBytes>>20)}
}

// size is the size of a file, -1 when it is missing
func size(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return -1
	}
	return info.Size()
}

// fileVersion is the size and modification time of a file, "-" when it is missing
func fileVersion(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return "-"
	}
	return fmt.Sprintf("%d|%d", info.Size(), info.ModTime().UnixNano())
}

// environment is all that openscad gets from the environment: none of the server's variables
// (they may hold secrets), a private home and the allowed library folders
func (r *Renderer) environment(home, tmp string) []string {
	return []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"XDG_DATA_HOME=" + filepath.Join(home, ".local", "share"),
		"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
		"TMPDIR=" + tmp,
		"LANG=C.UTF-8",
		"OPENSCADPATH=" + strings.Join(r.libraryPaths, string(os.PathListSeparator)),
	}
}

// RenderError is a render that failed because of the model: an OpenSCAD error, a timeout, a
// file outside the docs folder or a model without a surface. The API answers 422.
type RenderError struct {
	// Timeout is true when the render took too long
	Timeout bool
	// Message is readable for wiki editors and has no server paths
	Message string
}

func (e *RenderError) Error() string {
	return e.Message
}

// readDeps parses the make rule that openscad -d writes: "target: \ dep \ dep". Relative paths
// are relative to dir, the working directory of openscad.
func readDeps(path, dir string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var deps []string
	var cur strings.Builder
	target := true
	flush := func() {
		if cur.Len() == 0 {
			return
		}
		p := cur.String()
		cur.Reset()
		if target {
			return
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		deps = append(deps, filepath.Clean(p))
	}
	for i := 0; i < len(data); i++ {
		c := data[i]
		switch {
		case c == '\\' && i+1 < len(data) && (data[i+1] == '\n' || data[i+1] == '\r'):
			// a line continuation
			flush()
		case c == '\\' && i+1 < len(data):
			i++
			cur.WriteByte(data[i])
		case c == ':' && target && (i+1 == len(data) || data[i+1] == ' ' || data[i+1] == '\t' || data[i+1] == '\n'):
			cur.Reset()
			target = false
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			flush()
		default:
			cur.WriteByte(c)
		}
	}
	flush()
	if target {
		return nil, errors.New("no make rule")
	}
	return deps, nil
}

var (
	includePattern = regexp.MustCompile(`\b(?:include|use)\s*<([^>]*)>`)
	commentPattern = regexp.MustCompile(`(?s)/\*.*?\*/|//[^\n]*`)
)

// includeNames returns the names of the include and use statements of a source. Stripping the
// comments does not know string literals, so "//" in a string could hide a statement: the
// statements of the raw source count too, also those in comments (fail closed).
func includeNames(src []byte) []string {
	var names []string
	for _, text := range [][]byte{commentPattern.ReplaceAll(src, nil), src} {
		for _, m := range includePattern.FindAllSubmatch(text, -1) {
			names = append(names, string(m[1]))
		}
	}
	return slices.Compact(slices.Sorted(slices.Values(names)))
}

// checkIncludes refuses a .scad file whose include and use statements, also in the files they
// include, name files outside the docs folder and the library folders. It runs before
// openscad, so openscad does not even parse such files. import() and surface() take
// expressions, those files are checked after the render in the dependencies. It returns the
// files it found and the candidates it looked for in vain: a file added there later changes
// the render. With an error, it returns the files found before it. With limit > 0, files
// larger than limit bytes are not read: they are returned, their includes are not followed
// (the revision runs it during tree builds, a render without a limit).
func (r *Renderer) checkIncludes(path string, limit int64) ([]string, error) {
	seen := map[string]bool{}
	var files []string
	queue := []string{path}
	for len(queue) > 0 {
		file := queue[0]
		queue = queue[1:]
		if seen[file] {
			continue
		}
		seen[file] = true
		files = append(files, file)
		if len(seen) > maxIncludes {
			return files, &RenderError{Message: fmt.Sprintf("the model includes more than %d files", maxIncludes)}
		}
		src, err := readSource(file, limit)
		switch {
		case errors.Is(err, errSourceTooLarge):
			// the file counts by its version, its own includes are not followed
			continue
		case errors.Is(err, errNotRegular):
			return files, &RenderError{Message: fmt.Sprintf("%s is no regular file", filepath.Base(file))}
		case err != nil:
			return files, fmt.Errorf("unable to read %s: %w", file, err)
		}
		for _, name := range includeNames(src) {
			found, missing, err := r.findInclude(filepath.Dir(file), name)
			if err != nil {
				return files, err
			}
			files = append(files, missing...)
			switch {
			case found == "":
			case strings.EqualFold(filepath.Ext(found), ".scad"):
				queue = append(queue, found)
			default:
				files = append(files, found)
			}
		}
	}
	return files, nil
}

var (
	errNotRegular     = errors.New("no regular file")
	errSourceTooLarge = errors.New("file too large")
)

// readSource reads a .scad file for the include check. It opens the file without blocking and
// checks the open file, so a FIFO or device (also one swapped in after a check) is refused
// instead of blocking the read. With limit > 0, a file larger than limit bytes is
// errSourceTooLarge and at most limit bytes are read.
func readSource(path string, limit int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // the path is checked by the include check
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errNotRegular
	}
	if limit <= 0 {
		return io.ReadAll(f)
	}
	if info.Size() > limit {
		return nil, errSourceTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(data)) > limit {
		// it grew since the check
		return nil, errSourceTooLarge
	}
	return data, err
}

// findInclude finds the file of "include <name>" like openscad: next to the including file,
// then in the library folders. Only files in the allowed folders count. It also returns the
// candidates before the file that do not exist.
func (r *Renderer) findInclude(dir, name string) (string, []string, error) {
	candidates := []string{name}
	if !filepath.IsAbs(name) {
		candidates = []string{filepath.Join(dir, name)}
		for _, lib := range r.libraryPaths {
			candidates = append(candidates, filepath.Join(lib, name))
		}
	}
	var missing []string
	for _, c := range candidates {
		c = filepath.Clean(c)
		info, err := os.Stat(c) //nolint:gosec // only stat, the path is checked right after
		if err != nil || info.IsDir() {
			if r.allowed(c) {
				missing = append(missing, c)
			} else if _, lerr := os.Lstat(c); lerr == nil {
				// a link that points nowhere, maybe out of the docs folder later
				return "", nil, &RenderError{Message: fmt.Sprintf("<%s> is outside the docs folder", name)}
			}
			continue
		}
		if !r.allowed(c) {
			return "", nil, &RenderError{Message: fmt.Sprintf("<%s> is outside the docs folder", name)}
		}
		return c, missing, nil
	}
	// not found: openscad only warns about a missing include, and the name may be in a
	// comment. The candidates count as missing files, so adding one renders again; a file
	// that openscad finds elsewhere is refused by the check of the dependencies.
	return "", missing, nil
}

// allowed reports whether a path, with its symbolic links resolved, is inside the docs folder
// or a library folder
func (r *Renderer) allowed(path string) bool {
	real, ok := resolve(path)
	if !ok {
		return false
	}
	for _, root := range append([]string{r.realRoot}, r.libraryPaths...) {
		if rel, err := filepath.Rel(root, real); err == nil && (rel == "." || filepath.IsLocal(rel)) {
			return true
		}
	}
	return false
}

// resolve makes a path absolute and resolves its symbolic links. Of a missing path, it
// resolves the deepest folder that exists. A symbolic link that points nowhere is not
// resolved (false): it may point out of the docs folder once its target exists.
func resolve(path string) (string, bool) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", false
	}
	rest := ""
	for {
		if real, err := filepath.EvalSymlinks(path); err == nil {
			return filepath.Join(real, rest), true
		}
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			// it exists, so it is a link that points nowhere, or it cannot be checked
			return "", false
		}
		parent := filepath.Dir(path)
		if parent == path {
			return "", false
		}
		rest = filepath.Join(filepath.Base(path), rest)
		path = parent
	}
}

// noise are the openscad lines that say nothing about an error
var noise = []string{
	"ECHO:", "Geometries in cache", "Geometry cache size", "CGAL Polyhedrons in cache",
	"CGAL cache size", "CGAL Cache insert", "Total rendering time", "Compiling design",
	"Rendering Polygon Mesh", "Parsing design", "Normalized tree", "Converting to",
}

// cleanMessage makes the output of a failed openscad run readable: no statistics, no echo
// output, no server paths, at most maxMessageLines lines
func (r *Renderer) cleanMessage(output, tmp string, exitCode int) string {
	replacer := strings.NewReplacer(tmp+string(filepath.Separator), "", r.realRoot+string(filepath.Separator), "",
		r.root+string(filepath.Separator), "")
	var lines []string
	for line := range strings.SplitSeq(output, "\n") {
		line = strings.TrimRight(line, " \t\r")
		if line == "" || line[0] == ' ' || line[0] == '\t' || hasAnyPrefix(line, noise) {
			continue
		}
		lines = append(lines, replacer.Replace(line))
		if len(lines) == maxMessageLines {
			break
		}
	}
	msg := strings.Join(lines, "\n")
	if len(msg) > maxMessageBytes {
		msg = strings.ToValidUTF8(msg[:maxMessageBytes], "") + "…"
	}
	if msg == "" {
		msg = fmt.Sprintf("openscad failed with exit code %d", exitCode)
	}
	return msg
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// headBuffer keeps the first max bytes written to it
type headBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *headBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.buf.Len(); room > 0 {
		b.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func (b *headBuffer) String() string {
	return b.buf.String()
}
