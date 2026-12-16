package modelrender

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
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

// runSCAD renders a .scad file to STL with openscad in tmp and returns the STL and the files
// it read. It fails with a *RenderError when openscad fails, takes too long or used files
// outside the allowed folders.
func (r *Renderer) runSCAD(ctx context.Context, path, tmp string) ([]byte, []string, error) {
	if err := r.checkIncludes(path); err != nil {
		return nil, nil, err
	}
	out := filepath.Join(tmp, "model.stl")
	depsFile := filepath.Join(tmp, "deps.d")
	home := filepath.Join(tmp, "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		return nil, nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	// every argument is a path the server made absolute, so none starts with "-"
	args := []string{"-o", out, "-d", depsFile, path}
	name := r.binary
	if r.shell != "" {
		// ulimit applies to the shell, exec hands it to openscad; $0 is the limit
		name = r.shell
		args = append([]string{"-c", `ulimit -v "$0" && exec "$@"`, strconv.Itoa(r.memoryLimitKiB), r.binary}, args...)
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

	if err := cmd.Run(); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, nil, &RenderError{Timeout: true, Message: fmt.Sprintf("rendering took longer than %s", r.timeout)}
		}
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			return nil, nil, fmt.Errorf("unable to run openscad: %w", err)
		}
		return nil, nil, &RenderError{Message: r.cleanMessage(output.String(), tmp, exit.ExitCode())}
	}

	deps, err := readDeps(depsFile, cmd.Dir)
	if err != nil {
		return nil, nil, fmt.Errorf("unable to read the dependencies of %s: %w", path, err)
	}
	for _, d := range deps {
		if !r.allowed(d) {
			return nil, nil, &RenderError{Message: fmt.Sprintf("the model uses %s, which is outside the docs folder", r.shortPath(d))}
		}
	}
	data, err := os.ReadFile(out)
	if err != nil {
		return nil, nil, fmt.Errorf("unable to read the render of %s: %w", path, err)
	}
	if len(data) == 0 {
		return nil, nil, &RenderError{Message: errEmptyModel.Error()}
	}
	return data, deps, nil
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

// checkIncludes refuses a .scad file whose include and use statements, also in the files they
// include, name files outside the docs folder and the library folders. It runs before
// openscad, so openscad does not even parse such files. import() and surface() take
// expressions, those files are checked after the render in the dependencies.
func (r *Renderer) checkIncludes(path string) error {
	seen := map[string]bool{}
	queue := []string{path}
	for len(queue) > 0 {
		file := queue[0]
		queue = queue[1:]
		if seen[file] {
			continue
		}
		seen[file] = true
		if len(seen) > maxIncludes {
			return &RenderError{Message: fmt.Sprintf("the model includes more than %d files", maxIncludes)}
		}
		src, err := os.ReadFile(file)
		if err != nil {
			return fmt.Errorf("unable to read %s: %w", file, err)
		}
		for _, m := range includePattern.FindAllSubmatch(commentPattern.ReplaceAll(src, nil), -1) {
			name := string(m[1])
			found, err := r.findInclude(filepath.Dir(file), name)
			if err != nil {
				return err
			}
			if strings.EqualFold(filepath.Ext(found), ".scad") {
				queue = append(queue, found)
			}
		}
	}
	return nil
}

// findInclude finds the file of "include <name>" like openscad: next to the including file,
// then in the library folders. Only files in the allowed folders count.
func (r *Renderer) findInclude(dir, name string) (string, error) {
	candidates := []string{name}
	if !filepath.IsAbs(name) {
		candidates = []string{filepath.Join(dir, name)}
		for _, lib := range r.libraryPaths {
			candidates = append(candidates, filepath.Join(lib, name))
		}
	}
	for _, c := range candidates {
		info, err := os.Stat(c) //nolint:gosec // only stat, the path is checked right after
		if err != nil || info.IsDir() {
			continue
		}
		if !r.allowed(c) {
			return "", &RenderError{Message: fmt.Sprintf("<%s> is outside the docs folder", name)}
		}
		return c, nil
	}
	return "", &RenderError{Message: fmt.Sprintf("<%s> is not in the docs folder or a library folder", name)}
}

// allowed reports whether a path, with its symbolic links resolved, is inside the docs folder
// or a library folder
func (r *Renderer) allowed(path string) bool {
	real := resolve(path)
	for _, root := range append([]string{r.realRoot}, r.libraryPaths...) {
		if rel, err := filepath.Rel(root, real); err == nil && (rel == "." || filepath.IsLocal(rel)) {
			return true
		}
	}
	return false
}

// resolve resolves the symbolic links of a path. Of a missing file, it resolves the folder.
func resolve(path string) string {
	path = filepath.Clean(path)
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	if real, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
		return filepath.Join(real, filepath.Base(path))
	}
	return path
}

// shortPath shows a path relative to the docs folder when it is in there
func (r *Renderer) shortPath(path string) string {
	for _, root := range []string{r.root, r.realRoot} {
		if rel, err := filepath.Rel(root, path); err == nil && filepath.IsLocal(rel) {
			return filepath.ToSlash(rel)
		}
	}
	return path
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
