package wiki_test

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/configuration"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki/wikitest"
)

func TestTreeStructure(t *testing.T) {
	project := wikitest.New(t)
	tm := wiki.NewTreeManager(configuration.CurrentConfig.MkDocs)
	root := tm.Root()

	if root.ID != wiki.RootSectionID || root.Type != wiki.TypeSection {
		t.Fatalf("unexpected root: %+v", root)
	}
	if len(root.Documents) != 1 || root.Documents[0].Name != "index" {
		t.Fatalf("expected only index in root documents, got %+v", root.Documents)
	}
	// stylesheets only contains an extra_css file, blacklisted is on the blacklist
	if wikitest.FindDocument(root, "secret") != nil {
		t.Error("blacklisted document is in the tree")
	}
	if wikitest.FindResource(root, "extra.css") != nil {
		t.Error("extra_css file is in the tree")
	}
	if wikitest.FindDocument(root, ".hidden") != nil {
		t.Error("hidden document is in the tree")
	}

	guide := wikitest.FindSection(root, "guide")
	if guide == nil {
		t.Fatal("section guide not found")
	}
	setup := wikitest.FindDocument(guide, "setup")
	if setup == nil {
		t.Fatal("document setup not found")
	}
	wantPath := filepath.Join(project, "docs", "guide", "setup.md")
	if setup.Path != wantPath {
		t.Errorf("path = %s, want %s", setup.Path, wantPath)
	}
	if setup.SubURL != "guide/setup/" {
		t.Errorf("url = %q, want guide/setup/", setup.SubURL)
	}
	if setup.ID != tm.GenerateID(wantPath) {
		t.Error("document id is not derived from its path")
	}
	if tm.GetDocument(setup.ID) != setup {
		t.Error("GetDocument did not find the document")
	}
	if tm.GetSection(guide.ID) != guide {
		t.Error("GetSection did not find the section")
	}
	png := wikitest.FindResource(guide, "image.png")
	if png == nil || tm.GetResource(png.ID) != png {
		t.Error("resource image.png not found")
	}
	if tm.GetDocument("does-not-exist") != nil || tm.GetSection("nope") != nil || tm.GetResource("nope") != nil {
		t.Error("getter returned an item for an unknown id")
	}

	content, err := tm.ReadDocumentContent(setup)
	if err != nil || content != "# Setup\n\nSome text.\n" {
		t.Errorf("content = %q, %v", content, err)
	}
}

func TestValidateName(t *testing.T) {
	valid := []string{"a", "My Page", "über", "file.png", "a..b"}
	invalid := []string{"", ".", "..", "../x", "a/b", "a\\b", ".hidden", "x\x00y", "a\nb", "a\rb", "a\tb", "a\x1bb", "a\x7fb", "a\u0085b", "a\u2028b", "a\u2029b"}
	for _, n := range valid {
		if err := wiki.ValidateName(n); err != nil {
			t.Errorf("ValidateName(%q) = %v, want nil", n, err)
		}
	}
	for _, n := range invalid {
		if err := wiki.ValidateName(n); !errors.Is(err, wiki.ErrInvalidName) {
			t.Errorf("ValidateName(%q) = %v, want ErrInvalidName", n, err)
		}
	}
}

func TestCreateDelete(t *testing.T) {
	project := wikitest.New(t)
	docs := filepath.Join(project, "docs")
	tm := wiki.NewTreeManager(configuration.CurrentConfig.MkDocs)

	section, err := tm.CreateSection(wiki.RootSectionID, "new")
	if err != nil || section == nil {
		t.Fatalf("CreateSection: %v %v", section, err)
	}
	if _, err = os.Stat(filepath.Join(docs, "new")); err != nil {
		t.Fatal(err)
	}
	if _, err = tm.CreateSection(wiki.RootSectionID, "new"); !errors.Is(err, wiki.ErrAlreadyExists) {
		t.Errorf("duplicate section: %v", err)
	}
	if _, err = tm.CreateSection("unknown", "x"); !errors.Is(err, wiki.ErrNotFound) {
		t.Errorf("unknown parent: %v", err)
	}
	if _, err = tm.CreateSection(wiki.RootSectionID, "../escape"); !errors.Is(err, wiki.ErrInvalidName) {
		t.Errorf("path traversal: %v", err)
	}

	doc, err := tm.CreateDocument(section.ID, "page")
	if err != nil || doc == nil {
		t.Fatalf("CreateDocument: %v %v", doc, err)
	}
	if doc.Path != filepath.Join(docs, "new", "page.md") {
		t.Errorf("document path %s", doc.Path)
	}
	if _, err = tm.CreateDocument(section.ID, "page"); !errors.Is(err, wiki.ErrAlreadyExists) {
		t.Errorf("duplicate document: %v", err)
	}

	res, err := tm.CreateResource(section.ID, "data.bin", strings.NewReader("\x00\x01\x02"))
	if err != nil || res == nil {
		t.Fatalf("CreateResource: %v %v", res, err)
	}
	if b, _ := os.ReadFile(res.Path); string(b) != "\x00\x01\x02" {
		t.Errorf("resource content %q", b)
	}

	ok, err := tm.DeleteItem(section.ID, wiki.TypeSection)
	if !ok || err != nil {
		t.Fatalf("DeleteItem: %v %v", ok, err)
	}
	if _, err = os.Stat(filepath.Join(docs, "new")); !os.IsNotExist(err) {
		t.Error("section folder still exists")
	}
	if ok, _ = tm.DeleteItem("unknown", wiki.TypeDocument); ok {
		t.Error("deleting an unknown item reported success")
	}
	if _, err = tm.DeleteItem(wiki.RootSectionID, wiki.TypeSection); err == nil {
		t.Error("root section was deleted")
	}
}

func TestTreeChangeListener(t *testing.T) {
	wikitest.New(t)
	tm := wiki.NewTreeManager(configuration.CurrentConfig.MkDocs)
	var calls int
	tm.AddTreeChangeListener(func(oldTree, newTree *wiki.Section) {
		calls++
		if oldTree == newTree || newTree != tm.Root() {
			t.Error("listener got unexpected trees")
		}
	})
	if _, err := tm.CreateDocument(wiki.RootSectionID, "x"); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Errorf("listener called %d times, want 1", calls)
	}
}

// Readers and writers run concurrently; run with -race.
func TestTreeConcurrentAccess(t *testing.T) {
	wikitest.New(t)
	tm := wiki.NewTreeManager(configuration.CurrentConfig.MkDocs)
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			for j := range 20 {
				name := "doc" + string(rune('a'+i)) + string(rune('a'+j))
				d, err := tm.CreateDocument(wiki.RootSectionID, name)
				if err != nil {
					t.Error(err)
					return
				}
				if _, err = tm.DeleteItem(d.ID, wiki.TypeDocument); err != nil {
					t.Error(err)
				}
			}
		}(i)
		go func() {
			defer wg.Done()
			for range 50 {
				root := tm.Root()
				_ = wikitest.FindDocument(root, "index")
				tm.CreateItemTree()
			}
		}()
	}
	wg.Wait()
}

// A plain string is a valid theme in mkdocs.yml, it must not hide the extra_css setting
func TestExtraCSSIsIgnoredWithAPlainTheme(t *testing.T) {
	project := wikitest.New(t)
	config := "site_name: Test\ntheme: material\nextra_css:\n  - stylesheets/extra.css\n"
	if err := os.WriteFile(filepath.Join(project, "mkdocs.yml"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	tm := wiki.NewTreeManager(configuration.CurrentConfig.MkDocs)
	if r := wikitest.FindResource(tm.Root(), "extra.css"); r != nil {
		t.Fatalf("extra.css is in the tree: %+v", r)
	}
}

// Only the file extension is cut from the URL, not the ".md" of a folder name
func TestDocumentURLKeepsFolderNames(t *testing.T) {
	project := wikitest.New(t)
	dir := filepath.Join(project, "docs", "notes.md")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a b.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	tm := wiki.NewTreeManager(configuration.CurrentConfig.MkDocs)
	d := wikitest.FindDocument(tm.Root(), "a b")
	if d == nil {
		t.Fatal("document not found")
	}
	if want := "notes.md/a%20b/"; d.SubURL != want {
		t.Fatalf("got %q, want %q", d.SubURL, want)
	}
}

// a new document starts with front matter that has the title, as typed; the title is quoted
// where YAML needs it, and an index takes the title MkDocs shows for it
func TestCreateDocumentFrontMatter(t *testing.T) {
	wikitest.New(t)
	tm := wiki.NewTreeManager(configuration.CurrentConfig.MkDocs)
	section, err := tm.CreateSection(wiki.RootSectionID, "guide-to_x")
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"Waschmaschine Anleitung": "title: Waschmaschine Anleitung",
		"Rezept: Käse # 1":        `title: 'Rezept: Käse # 1'`,
		"it's":                    `title: it's`,
		"true":                    `title: 'true'`,
		"index":                   "title: Guide to x",
	} {
		doc, err := tm.CreateDocument(section.ID, name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		data, err := os.ReadFile(doc.Path)
		if err != nil {
			t.Fatal(err)
		}
		if got := string(data); got != "---\n"+want+"\n---\n\n" {
			t.Errorf("%s: %q", name, got)
		}
		if doc.Title == "" || (name != "index" && doc.Title != name) {
			t.Errorf("%s: title %q", name, doc.Title)
		}
	}
}

// Creations through the tree manager refuse the paths of files on their way to the server; a
// folder that a reserved file needs may be created
func TestCreateRefusesReservedPaths(t *testing.T) {
	wikitest.New(t)
	tm := wiki.NewTreeManager(configuration.CurrentConfig.MkDocs)
	reserved := map[string]bool{"guide/pic.png": true, "guide/sub": true, "guide/page.md": true}
	// guide/needed is the folder of a reserved file
	above := map[string]bool{"guide/needed": true}
	var asked []string
	tm.SetReservedPaths(func(rel string, folder bool) bool {
		asked = append(asked, rel)
		return reserved[rel] || !folder && above[rel]
	})
	guide := tm.GenerateID(filepath.Join(tm.RootPath(), "guide"))
	if _, err := tm.CreateResource(guide, "pic.png", strings.NewReader("x")); !errors.Is(err, wiki.ErrAlreadyExists) {
		t.Errorf("CreateResource: %v", err)
	}
	if _, err := tm.CreateSection(guide, "sub"); !errors.Is(err, wiki.ErrAlreadyExists) {
		t.Errorf("CreateSection: %v", err)
	}
	if _, err := tm.CreateDocument(guide, "page"); !errors.Is(err, wiki.ErrAlreadyExists) {
		t.Errorf("CreateDocument: %v", err)
	}
	_, err := tm.CreateResource(guide, "needed", strings.NewReader("x"))
	var exists *wiki.ExistsError
	if !errors.As(err, &exists) || !exists.Reserved || exists.Path != "guide/needed" {
		t.Errorf("CreateResource at a needed folder: %v", err)
	}
	if _, err := tm.CreateSection(guide, "needed"); err != nil {
		t.Errorf("CreateSection of a needed folder: %v", err)
	}
	if _, err := tm.CreateResource(guide, "free.png", strings.NewReader("x")); err != nil {
		t.Errorf("a free path: %v", err)
	}
	if want := "guide/free.png"; asked[len(asked)-1] != want {
		t.Errorf("asked %v, want %s last", asked, want)
	}
	// a file that is there is not reserved
	_, err = tm.CreateResource(guide, "free.png", strings.NewReader("x"))
	if !errors.As(err, &exists) || exists.Reserved || exists.Path != "guide/free.png" {
		t.Errorf("CreateResource at an existing file: %v", err)
	}
}

// The url of a document is where MkDocs serves its page: index.md and README.md are the page of
// their folder, also without use_directory_urls
func TestDocumentURL(t *testing.T) {
	for _, c := range []struct {
		relPath     string
		directories bool
		hasIndex    bool
		want        string
	}{
		{"index.md", true, true, ""},
		{"index.md", false, true, "index.html"},
		{"guide/setup.md", true, false, "guide/setup/"},
		{"guide/setup.md", false, false, "guide/setup.html"},
		{"Foo/index.md", true, true, "Foo/"},
		{"Foo/index.md", false, true, "Foo/index.html"},
		{"Smart Home/README.md", true, false, "Smart%20Home/"},
		{"Smart Home/README.md", false, false, "Smart%20Home/index.html"},
		// MkDocs leaves a README next to an index.md out of the site
		{"Foo/README.md", true, true, "Foo/README/"},
		{"README.md", true, false, ""},
		// both names are case-sensitive, as in MkDocs
		{"Foo/Index.md", true, false, "Foo/Index/"},
		{"Foo/readme.md", true, false, "Foo/readme/"},
		{"notes.md/a b.md", true, false, "notes.md/a%20b/"},
	} {
		if got := wiki.DocumentURL(c.relPath, c.directories, c.hasIndex); got != c.want {
			t.Errorf("DocumentURL(%q, %v, %v) = %q, want %q", c.relPath, c.directories, c.hasIndex, got, c.want)
		}
	}
}

// The tree uses the rules of DocumentURL and use_directory_urls of mkdocs.yml
func TestTreeDocumentURLs(t *testing.T) {
	project := wikitest.New(t)
	docs := filepath.Join(project, "docs")
	for name, content := range map[string]string{
		"guide/index.md":   "# Guide\n",
		"guide/README.md":  "# Readme\n",
		"Smart/README.md":  "# Smart\n",
		"Smart/devices.md": "# Devices\n",
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(docs, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(docs, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	urls := func(tm *wiki.TreeManager) map[string]string {
		out := map[string]string{}
		for s := range tm.Root().Walk() {
			for _, d := range s.Documents {
				out[d.RelPath] = d.SubURL
			}
		}
		return out
	}
	tm := wiki.NewTreeManager(configuration.CurrentConfig.MkDocs)
	want := map[string]string{"index.md": "", "guide/setup.md": "guide/setup/", "guide/index.md": "guide/",
		"guide/README.md": "guide/README/", "Smart/README.md": "Smart/", "Smart/devices.md": "Smart/devices/"}
	if got := urls(tm); !maps.Equal(got, want) {
		t.Errorf("urls = %v, want %v", got, want)
	}

	config := configuration.CurrentConfig.MkDocs.ConfigFile
	data, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(config, append(data, []byte("use_directory_urls: false\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	tm.CreateItemTree()
	want = map[string]string{"index.md": "index.html", "guide/setup.md": "guide/setup.html", "guide/index.md": "guide/index.html",
		"guide/README.md": "guide/README.html", "Smart/README.md": "Smart/index.html", "Smart/devices.md": "Smart/devices.html"}
	if got := urls(tm); !maps.Equal(got, want) {
		t.Errorf("without directory urls: %v, want %v", got, want)
	}
}
