package wiki_test

import (
	"errors"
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
	tm.CreateItemTree()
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
	tm.CreateItemTree()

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

func TestTreeLookups(t *testing.T) {
	wikitest.New(t)
	tm := wiki.NewTreeManager(configuration.CurrentConfig.MkDocs)
	if tm.Root() != nil || tm.GetSection(wiki.RootSectionID) != nil || tm.SectionAt("") != nil {
		t.Fatal("the tree manager has a tree before the first build")
	}
	tm.CreateItemTree()

	root := tm.Root()
	if tm.SectionAt("") != root || tm.GetSection(wiki.RootSectionID) != root {
		t.Error("the root is not found by path and id")
	}
	guide := wikitest.FindSection(root, "guide")
	if tm.SectionAt("guide") != guide || tm.GetSection(guide.ID) != guide {
		t.Error("guide is not found by path and id")
	}
	setup := wikitest.FindDocument(root, "setup")
	if tm.DocumentAt("guide/setup.md") != setup || tm.GetDocument(setup.ID) != setup {
		t.Error("setup is not found by path and id")
	}
	image := wikitest.FindResource(root, "image.png")
	if tm.ResourceAt("guide/image.png") != image || tm.GetResource(image.ID) != image {
		t.Error("image.png is not found by path and id")
	}
	// the type is part of the lookup
	if tm.DocumentAt("guide/image.png") != nil || tm.ResourceAt("guide/setup.md") != nil || tm.SectionAt("guide/setup.md") != nil ||
		tm.GetDocument(image.ID) != nil || tm.GetSection(setup.ID) != nil {
		t.Error("an item is found as another type")
	}
	if tm.DocumentAt("guide/missing.md") != nil || tm.DocumentAt("blacklisted/secret.md") != nil {
		t.Error("a path without an item is found")
	}

	// the lookups follow the new snapshot
	d, err := tm.CreateDocument(guide.ID, "new")
	if err != nil {
		t.Fatal(err)
	}
	if tm.DocumentAt("guide/new.md") != d || tm.GetDocument(d.ID) != d {
		t.Error("the new document is not found")
	}
}

func TestTreeChangeListener(t *testing.T) {
	wikitest.New(t)
	tm := wiki.NewTreeManager(configuration.CurrentConfig.MkDocs)
	tm.CreateItemTree()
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
	tm.CreateItemTree()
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
	tm.CreateItemTree()
	if r := wikitest.FindResource(tm.Root(), "extra.css"); r != nil {
		t.Fatalf("extra.css is in the tree: %+v", r)
	}
}

// a new document starts with front matter that has the title, as typed; the title is quoted
// where YAML needs it, and an index takes the title MkDocs shows for it
func TestCreateDocumentFrontMatter(t *testing.T) {
	wikitest.New(t)
	tm := wiki.NewTreeManager(configuration.CurrentConfig.MkDocs)
	tm.CreateItemTree()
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
	tm.CreateItemTree()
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
