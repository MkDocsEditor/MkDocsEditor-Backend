package api

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
)

// Conditions on the version of a resource, see docs/offline-resources.md section 14

// CodePreconditionFailed is the code of a 412: the file is not the version the condition names
const CodePreconditionFailed = "precondition-failed"

// headerIfMatch is the condition of a conditional delete
const headerIfMatch = "If-Match"

var ifMatchPattern = regexp.MustCompile(`^"sha256:([0-9a-f]{64})"$`)

// parseIfMatch reads If-Match: "sha256:<hex>". It returns the hash, "" without the header.
func parseIfMatch(h string) (string, error) {
	h = strings.TrimSpace(h)
	if h == "" {
		return "", nil
	}
	m := ifMatchPattern.FindStringSubmatch(h)
	if m == nil {
		return "", errors.New(`If-Match must be "sha256:<64 lowercase hex digits>"`)
	}
	return m[1], nil
}

// versionChangedError is a resource that is not the version a condition names
type versionChangedError struct {
	// current is the sha256 of the file now
	current string
}

func (e *versionChangedError) Error() string {
	return "the file has another version now (sha256 " + e.current + ")"
}

// resourceVersionCheck returns the check of DeleteItemIf for a resource that must have the
// sha256 want. The file is hashed before the tree lock; under the lock it is hashed again only
// when it is another file or its size or modification time changed, so a large file does not
// hold the lock while it is hashed.
func (rs *RestService) resourceVersionCheck(id string, want string) func(absPath string) error {
	var before os.FileInfo
	var beforeHash string
	if p := rs.treeManager.ItemPath(id, wiki.TypeResource); p != "" {
		if info, err := os.Stat(p); err == nil {
			if h, err := wiki.FileSHA256(p); err == nil {
				before, beforeHash = info, h
			}
		}
	}
	return func(absPath string) error {
		info, err := os.Stat(absPath)
		if err != nil {
			return fmt.Errorf("unable to check the version of %s: %w", absPath, err)
		}
		current := beforeHash
		if before == nil || !os.SameFile(before, info) || before.Size() != info.Size() || !before.ModTime().Equal(info.ModTime()) {
			if current, err = wiki.FileSHA256(absPath); err != nil {
				return fmt.Errorf("unable to check the version of %s: %w", absPath, err)
			}
		}
		if current != want {
			return &versionChangedError{current: current}
		}
		return nil
	}
}
