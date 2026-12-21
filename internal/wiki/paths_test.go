package wiki_test

import (
	"path/filepath"
	"testing"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
)

func TestWithin(t *testing.T) {
	root := filepath.Join(t.TempDir(), "docs")
	for _, rel := range []string{"a.png", "Garten/beet.png", ".", "", "a/../b.png", "x..y.png"} {
		p, err := wiki.Within(root, filepath.FromSlash(rel))
		if err != nil {
			t.Errorf("%q: %v", rel, err)
			continue
		}
		if want := filepath.Join(root, filepath.FromSlash(rel)); p != want {
			t.Errorf("%q: %s, want %s", rel, p, want)
		}
	}
	for _, rel := range []string{"..", "../x.png", "a/../../x.png", "../docs-other/x.png"} {
		if p, err := wiki.Within(root, filepath.FromSlash(rel)); err == nil {
			t.Errorf("%q: %s, want an error", rel, p)
		}
	}
}
