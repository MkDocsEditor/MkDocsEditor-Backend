package wiki

import (
	"fmt"
	"path"
	"path/filepath"
	"strings"
)

// IsInside reports whether p is the path dir or below it ("" is the docs folder)
func IsInside(p string, dir string) bool {
	if dir == "" {
		return true
	}
	_, ok := MovePath(p, dir, dir)
	return ok
}

// MovePath maps p to its new path if p is oldPath or below it
func MovePath(p string, oldPath string, newPath string) (string, bool) {
	if p == oldPath {
		return newPath, true
	}
	if after, ok := strings.CutPrefix(p, oldPath+"/"); ok {
		return path.Join(newPath, after), true
	}
	return "", false
}

// Within joins rel onto root and fails when the result is not inside root (or root itself).
// Paths are validated before they get here (canonical uuids, valid names, no symbolic links),
// so this only guards against a mistake in that validation.
func Within(root string, rel string) (string, error) {
	root = filepath.Clean(root)
	// Join cleans the result: no .. is left in it
	p := filepath.Join(root, rel)
	if !strings.HasPrefix(p, root) {
		return "", fmt.Errorf("the path %s is outside of %s", rel, root)
	}
	// a sibling with the same beginning (docs-other next to docs) is outside too
	if p != root && !strings.HasPrefix(p, strings.TrimSuffix(root, string(filepath.Separator))+string(filepath.Separator)) {
		return "", fmt.Errorf("the path %s is outside of %s", rel, root)
	}
	return p, nil
}
