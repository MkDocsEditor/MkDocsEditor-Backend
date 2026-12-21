package wiki_test

import (
	"encoding/json"
	"os"
	"path"
	"strings"
	"testing"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
)

// The text of a new page is pinned by a fixture that the web app and the Android app share
func TestNewPageText(t *testing.T) {
	data, err := os.ReadFile("testdata/page-template.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Cases []struct {
			Path string `json:"path"`
			Text string `json:"text"`
		} `json:"cases"`
	}
	if err = json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Cases) == 0 {
		t.Fatal("no cases")
	}
	for _, c := range fixture.Cases {
		if got := wiki.NewPageText(c.Path); got != c.Text {
			t.Errorf("%s: %q, want %q", c.Path, got, c.Text)
		}
		// the front matter gives back exactly the name as typed
		meta, _ := wiki.ParsePageMeta(c.Text)
		name := strings.TrimSuffix(path.Base(c.Path), wiki.MarkdownFileExtension)
		if meta.Title == nil || !strings.EqualFold(name, "index") && !strings.EqualFold(name, "README") && *meta.Title != name {
			t.Errorf("%s: title %v", c.Path, meta.Title)
		}
	}
}
