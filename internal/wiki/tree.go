// Package wiki is the file structure of a MkDocs project: the tree of sections, documents and
// resources in the docs folder, and the file watcher that keeps it current.
package wiki

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"log"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/configuration"
	"github.com/OneOfOne/xxhash"
)

const (
	TypeSection  = "section"
	TypeDocument = "document"
	TypeResource = "resource"

	// RootSectionID is the id of the root section of the tree
	RootSectionID = "root"

	MarkdownFileExtension = ".md"
)

var (
	// ErrInvalidName is returned when a section, document or resource name is not a plain file name
	ErrInvalidName = errors.New("invalid name")
	// ErrAlreadyExists is returned when the target of a create or rename operation already exists
	ErrAlreadyExists = errors.New("target already exists")
	// ErrNotFound is returned when an item does not exist
	ErrNotFound = errors.New("item not found")
)

// ExistsError is the ErrAlreadyExists of a creation: Path, relative to the docs folder, is taken.
// Reserved is true when no file is there, but a file on its way to the server holds the path or
// needs it as its folder (docs/offline-resources.md section 9).
type ExistsError struct {
	Name     string
	Path     string
	Reserved bool
}

func (e *ExistsError) Error() string {
	if e.Reserved {
		return fmt.Sprintf("%v: %s (reserved for a file on its way)", ErrAlreadyExists, e.Name)
	}
	return fmt.Sprintf("%v: %s", ErrAlreadyExists, e.Name)
}

// Unwrap makes errors.Is(err, ErrAlreadyExists) true
func (e *ExistsError) Unwrap() error {
	return ErrAlreadyExists
}

type (
	Section struct {
		Type        string      `json:"type"`
		ID          string      `json:"id"`
		Name        string      `json:"name"`
		Path        string      `json:"-"`
		RelPath     string      `json:"path"`
		Index       string      `json:"index"`
		Subsections []*Section  `json:"subsections"`
		Documents   []*Document `json:"documents"`
		Resources   []*Resource `json:"resources"`
	}

	Document struct {
		Type     string    `json:"type"`
		ID       string    `json:"id"`
		Name     string    `json:"name"`
		Path     string    `json:"-"`
		RelPath  string    `json:"path"`
		Filesize int64     `json:"filesize"`
		ModTime  time.Time `json:"modtime"`
		SubURL   string    `json:"url"`
		// Title is the page name as MkDocs shows it, see docs/page-meta.md
		Title string   `json:"title"`
		Meta  PageMeta `json:"meta"`
	}

	Resource struct {
		Type     string    `json:"type"`
		ID       string    `json:"id"`
		Name     string    `json:"name"`
		Path     string    `json:"-"`
		RelPath  string    `json:"path"`
		Filesize int64     `json:"filesize"`
		ModTime  time.Time `json:"modtime"`
		MimeType string    `json:"mimeType"`
		Kind     string    `json:"kind"`
		// Thumbnail is true when GET /resource/{id}/thumbnail/ works for the resource
		Thumbnail bool `json:"thumbnail"`
		// Model is true when GET /resource/{id}/model/ returns the resource as STL, see
		// docs/models.md
		Model bool `json:"model"`
		// ModelRevision changes whenever GET /resource/{id}/model/ and the thumbnail of a model
		// change, also through the files a .scad file includes. It is only set when Model is
		// true, see docs/models.md.
		ModelRevision string `json:"modelRevision,omitempty"`
	}
)

// Walk iterates over the section and all sections below it, parents first. A nil section is empty.
func (s *Section) Walk() iter.Seq[*Section] {
	return func(yield func(*Section) bool) {
		s.visit(yield)
	}
}

func (s *Section) visit(yield func(*Section) bool) bool {
	if s == nil {
		return true
	}
	if !yield(s) {
		return false
	}
	for _, sub := range s.Subsections {
		if !sub.visit(yield) {
			return false
		}
	}
	return true
}

// TreeManager keeps an in memory representation of the file structure of the docs folder.
//
// The tree is an immutable snapshot: every change on disk (made through the TreeManager or
// detected by the file watcher) builds a new tree and swaps it in. Items returned by the
// getters never change after they have been returned and can be used without locking.
type TreeManager struct {
	// lock guards the tree pointer
	lock sync.RWMutex
	// fsLock serializes modifications of the docs folder made through the TreeManager
	fsLock sync.Mutex
	// buildLock serializes tree rebuilds so listeners see them in order
	buildLock sync.Mutex

	rootPath string
	mkdocs   configuration.MkDocsConfiguration
	tree     *Section

	listenerLock sync.Mutex
	listeners    []func(oldTree *Section, newTree *Section)

	// meta caches the front matter of the documents; build counts the tree builds
	meta  metaCache
	build uint64
	// models says which 3D model features work, modelRevision gives the ModelRevision of a
	// model resource; both guarded by buildLock
	models        ModelPreviews
	modelRevision func(*Resource) string

	// reserved says whether a path is reserved for a file on its way to the server, see
	// SetReservedPaths; guarded by fsLock
	reserved func(relPath string, folder bool) bool
}

// NewTreeManager creates a TreeManager for the configured docs path and builds the initial tree
func NewTreeManager(mkdocs configuration.MkDocsConfiguration) *TreeManager {
	treeManager := &TreeManager{
		rootPath: filepath.Clean(mkdocs.DocsPath),
		mkdocs:   mkdocs,
	}
	treeManager.CreateItemTree()
	return treeManager
}

// SetModelPreviews sets which 3D model features work and the function that gives the
// ModelRevision of a model resource (nil for none), and rebuilds the tree, so the fields model,
// thumbnail and modelRevision of the resources match. revision is called during tree builds
// for the resources whose Model is true.
func (tm *TreeManager) SetModelPreviews(p ModelPreviews, revision func(*Resource) string) {
	tm.buildLock.Lock()
	tm.models = p
	tm.modelRevision = revision
	tm.buildLock.Unlock()
	tm.CreateItemTree()
}

// LockFS serializes a change of the docs folder with the changes made through the TreeManager
func (tm *TreeManager) LockFS() {
	tm.fsLock.Lock()
}

// UnlockFS ends LockFS
func (tm *TreeManager) UnlockFS() {
	tm.fsLock.Unlock()
}

// SetReservedPaths sets the function that says whether a path relative to the docs folder is
// reserved for a file on its way to the server, see docs/offline-resources.md section 9. folder
// is true for a new folder, which may be one a reserved file needs; files and pages may not lie
// above one. Every creation through the TreeManager refuses a reserved path with
// ErrAlreadyExists. The function is called with fsLock held, so it must not call LockFS or a
// method that changes the docs folder.
func (tm *TreeManager) SetReservedPaths(f func(relPath string, folder bool) bool) {
	tm.fsLock.Lock()
	defer tm.fsLock.Unlock()
	tm.reserved = f
}

// RootPath returns the path of the docs folder
func (tm *TreeManager) RootPath() string {
	return tm.rootPath
}

// ConfigFile returns the path of mkdocs.yml
func (tm *TreeManager) ConfigFile() string {
	return tm.mkdocs.ConfigFile
}

// AddTreeChangeListener registers a function that is called after the tree has been rebuilt.
// It is called synchronously, in the order of the rebuilds.
func (tm *TreeManager) AddTreeChangeListener(f func(oldTree *Section, newTree *Section)) {
	tm.listenerLock.Lock()
	defer tm.listenerLock.Unlock()
	tm.listeners = append(tm.listeners, f)
}

// Root returns the current snapshot of the tree
func (tm *TreeManager) Root() *Section {
	tm.lock.RLock()
	defer tm.lock.RUnlock()
	return tm.tree
}

// CreateItemTree traverses the docs directory and puts all files into a new tree snapshot
func (tm *TreeManager) CreateItemTree() {
	tm.buildLock.Lock()
	defer tm.buildLock.Unlock()

	tm.build++
	ignore := tm.newIgnoreMatcher()
	parent, name := filepath.Split(tm.rootPath)
	root := tm.createSectionForTree(parent, name, RootSectionID)
	tm.populateItemTree(root, root.Path, ignore)
	setSectionIndexes(root)
	setDocumentURLs(root, readUseDirectoryURLs(tm.mkdocs.ConfigFile))
	tm.meta.prune(tm.build)

	tm.lock.Lock()
	oldTree := tm.tree
	tm.tree = root
	tm.lock.Unlock()

	tm.listenerLock.Lock()
	listeners := slices.Clone(tm.listeners)
	tm.listenerLock.Unlock()
	for _, l := range listeners {
		l(oldTree, root)
	}
}

// recursive function that creates a subtree of the complete item tree
func (tm *TreeManager) populateItemTree(section *Section, path string, ignore func(string) bool) {
	files, err := os.ReadDir(path)
	if err != nil {
		log.Printf("Unable to read directory %s: %v", path, err)
		return
	}

	for _, f := range files {
		totalPath := filepath.Join(path, f.Name())
		if ignore(totalPath) {
			continue
		}

		if f.IsDir() {
			subSection := tm.createSectionForTree(path, f.Name(), "")
			section.Subsections = append(section.Subsections, subSection)
			tm.populateItemTree(subSection, subSection.Path, ignore)
			continue
		}

		info, err := f.Info()
		if err != nil {
			// the file was removed while reading the directory
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if strings.HasSuffix(info.Name(), MarkdownFileExtension) {
			section.Documents = append(section.Documents, tm.createDocumentForTree(path, info))
		} else {
			section.Resources = append(section.Resources, tm.createResourceForTree(path, info))
		}
	}
}

// setSectionIndexes sets the index document id of every section
func setSectionIndexes(s *Section) {
	for section := range s.Walk() {
		if d := SectionIndexDocument(section); d != nil {
			section.Index = d.ID
		}
	}
}

// setDocumentURLs sets the url of every document: where MkDocs serves the page, see DocumentURL
func setDocumentURLs(s *Section, directoryURLs bool) {
	for section := range s.Walk() {
		hasIndex := slices.ContainsFunc(section.Documents, func(d *Document) bool { return d.Name == "index" })
		for _, d := range section.Documents {
			d.SubURL = DocumentURL(d.RelPath, directoryURLs, hasIndex)
		}
	}
}

// DocumentURL is the path, relative to the site root, at which MkDocs serves the page of a
// document (its rules in mkdocs/structure/files.py):
//
//   - index.md is the page of its folder: "Foo/" ("" for the docs folder), or "Foo/index.html"
//     without use_directory_urls;
//   - README.md is the same, unless the folder has an index.md: MkDocs leaves the README out of
//     the site then, and it keeps the form of an ordinary page;
//   - any other page is "Foo/bar/", or "Foo/bar.html" without use_directory_urls.
//
// Both names are case-sensitive, as in MkDocs. Every segment is escaped; the ".md" of a folder
// name stays. folderHasIndex says whether the folder of the document has an index.md.
func DocumentURL(relPath string, directoryURLs bool, folderHasIndex bool) string {
	dir, file := path.Split(relPath)
	stem := strings.TrimSuffix(file, MarkdownFileExtension)
	if stem == "README" && !folderHasIndex {
		stem = "index"
	}
	var b strings.Builder
	for element := range strings.SplitSeq(strings.TrimSuffix(dir, "/"), "/") {
		if element != "" {
			b.WriteString(url.PathEscape(element) + "/")
		}
	}
	switch {
	case !directoryURLs:
		b.WriteString(url.PathEscape(stem) + ".html")
	case stem != "index":
		b.WriteString(url.PathEscape(stem) + "/")
	}
	return b.String()
}

// relPath returns the path of an item relative to the docs folder, slash separated
func (tm *TreeManager) relPath(absPath string) string {
	rel, err := filepath.Rel(tm.rootPath, absPath)
	if err != nil || rel == "." {
		return ""
	}
	return filepath.ToSlash(rel)
}

// newIgnoreMatcher returns a function that reports whether a path should be left out of the tree.
// Hidden files and folders, the extra_css files of mkdocs.yml and the configured blacklist are ignored.
func (tm *TreeManager) newIgnoreMatcher() func(path string) bool {
	blocked := tm.BlockedPaths()
	return func(path string) bool {
		if strings.HasPrefix(filepath.Base(path), ".") {
			return true
		}
		rel, err := filepath.Rel(tm.rootPath, path)
		if err != nil {
			return false
		}
		return slices.Contains(blocked, filepath.ToSlash(rel))
	}
}

// BlockedPaths are the paths that are no items: the blacklist and the extra_css files
func (tm *TreeManager) BlockedPaths() []string {
	blocked := slices.Clone(tm.mkdocs.Blacklist)
	if extraCSS, err := readExtraCSS(tm.mkdocs.ConfigFile); err == nil {
		blocked = append(blocked, extraCSS...)
	}
	return blocked
}

// creates a (non-cryptographic) hash of the given string
func createHash(s string) string {
	return strconv.FormatUint(xxhash.ChecksumString64(s), 10)
}

// GenerateID generates the item id for the given path
func (tm *TreeManager) GenerateID(path string) string {
	if filepath.Clean(path) == tm.rootPath {
		return RootSectionID
	}
	return createHash(path)
}

// IDOfRelPath returns the item id of a path relative to the docs folder
func (tm *TreeManager) IDOfRelPath(rel string) string {
	return tm.GenerateID(filepath.Join(tm.rootPath, filepath.FromSlash(rel)))
}

// creates a section object for storing in the tree
func (tm *TreeManager) createSectionForTree(path string, name string, id string) *Section {
	sectionPath := filepath.Join(path, name)
	if id == "" {
		id = tm.GenerateID(sectionPath)
	}
	return &Section{
		Type:        TypeSection,
		ID:          id,
		Name:        name,
		Path:        sectionPath,
		RelPath:     tm.relPath(sectionPath),
		Documents:   []*Document{},
		Subsections: []*Section{},
		Resources:   []*Resource{},
	}
}

// creates a document object for storing in the tree
func (tm *TreeManager) createDocumentForTree(parentFolderPath string, f os.FileInfo) *Document {
	fileName := f.Name()
	documentPath := filepath.Join(parentFolderPath, fileName)

	relPath := tm.relPath(documentPath)
	meta, title := tm.meta.get(documentPath, relPath, f, tm.build)
	return &Document{
		Type:     TypeDocument,
		ID:       tm.GenerateID(documentPath),
		Name:     strings.TrimSuffix(fileName, MarkdownFileExtension),
		Path:     documentPath,
		RelPath:  relPath,
		Filesize: f.Size(),
		ModTime:  f.ModTime(),
		Title:    title,
		Meta:     meta,
	}
}

// creates a resource object for storing in the tree
func (tm *TreeManager) createResourceForTree(parentFolderPath string, f os.FileInfo) *Resource {
	resourcePath := filepath.Join(parentFolderPath, f.Name())
	mimeType := MimeTypeOf(f.Name())
	r := &Resource{
		Type:      TypeResource,
		ID:        tm.GenerateID(resourcePath),
		Name:      f.Name(),
		Path:      resourcePath,
		RelPath:   tm.relPath(resourcePath),
		Filesize:  f.Size(),
		ModTime:   f.ModTime(),
		MimeType:  mimeType,
		Kind:      ResourceKind(mimeType),
		Thumbnail: tm.models.HasThumbnail(mimeType),
		Model:     tm.models.HasModel(mimeType),
	}
	if r.Model && tm.modelRevision != nil {
		r.ModelRevision = tm.modelRevision(r)
	}
	return r
}

// GetSection finds a section with the given id in the document tree
func (tm *TreeManager) GetSection(id string) *Section {
	for s := range tm.Root().Walk() {
		if s.ID == id {
			return s
		}
	}
	return nil
}

// GetDocument finds a document with the given id in the document tree
func (tm *TreeManager) GetDocument(id string) *Document {
	for s := range tm.Root().Walk() {
		if i := slices.IndexFunc(s.Documents, func(d *Document) bool { return d.ID == id }); i >= 0 {
			return s.Documents[i]
		}
	}
	return nil
}

// GetResource finds a resource with the given id in the document tree
func (tm *TreeManager) GetResource(id string) *Resource {
	for s := range tm.Root().Walk() {
		if i := slices.IndexFunc(s.Resources, func(r *Resource) bool { return r.ID == id }); i >= 0 {
			return s.Resources[i]
		}
	}
	return nil
}

// ReadDocumentContent reads the current content of the given document from disk
func (tm *TreeManager) ReadDocumentContent(d *Document) (string, error) {
	data, err := os.ReadFile(d.Path)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// ValidateName checks that a name given by a client is a plain, visible file name
// that cannot escape its parent folder. Control characters are rejected because names end up
// in the plain log lines, where a line break would forge a log entry.
func ValidateName(name string) error {
	// the line and paragraph separators end a line in some YAML readers (PyYAML) but not in
	// others (yaml.v3), which would read a page title differently
	if name == "" || strings.ContainsAny(name, "/\\\u2028\u2029") || strings.HasPrefix(name, ".") || strings.ContainsFunc(name, unicode.IsControl) {
		return fmt.Errorf("%w: %q", ErrInvalidName, name)
	}
	return nil
}

func FileExists(filePath string) (bool, error) {
	_, err := os.Stat(filePath)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return false, err
}

// prepares the path of a new child item of the given parent section. Caller holds fsLock.
func (tm *TreeManager) newChildPath(parentSectionID string, fileName string, folder bool) (string, error) {
	if err := ValidateName(fileName); err != nil {
		return "", err
	}
	parent := tm.GetSection(parentSectionID)
	if parent == nil {
		return "", fmt.Errorf("%w: parent section %s", ErrNotFound, parentSectionID)
	}
	filePath := filepath.Join(parent.Path, fileName)
	exists, err := FileExists(filePath)
	if err != nil {
		return "", err
	}
	if exists {
		return "", &ExistsError{Name: fileName, Path: tm.relPath(filePath)}
	}
	if tm.reserved != nil && tm.reserved(tm.relPath(filePath), folder) {
		return "", &ExistsError{Name: fileName, Path: tm.relPath(filePath), Reserved: true}
	}
	return filePath, nil
}

// CreateSection creates a new section with the given name as a child of the given parent section
func (tm *TreeManager) CreateSection(parentSectionID string, sectionName string) (*Section, error) {
	tm.fsLock.Lock()
	defer tm.fsLock.Unlock()

	sectionPath, err := tm.newChildPath(parentSectionID, sectionName, true)
	if err != nil {
		return nil, err
	}
	if err = os.Mkdir(sectionPath, 0o755); err != nil {
		return nil, err
	}
	tm.CreateItemTree()
	return tm.GetSection(tm.GenerateID(sectionPath)), nil
}

// CreateDocument creates a new document as a child of the given parent section. It starts with
// front matter that has the title.
func (tm *TreeManager) CreateDocument(parentSectionID string, documentName string) (*Document, error) {
	tm.fsLock.Lock()
	defer tm.fsLock.Unlock()

	if err := ValidateName(documentName); err != nil {
		return nil, err
	}
	documentPath, err := tm.newChildPath(parentSectionID, documentName+MarkdownFileExtension, false)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(documentPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	// the front matter is a convenience: if it cannot be written, the document stays empty
	if _, err = f.WriteString(NewPageText(tm.relPath(documentPath))); err != nil {
		log.Printf("Unable to write the front matter of the new document %s: %v", documentName, err)
	}
	if err = f.Close(); err != nil {
		return nil, err
	}
	tm.CreateItemTree()
	return tm.GetDocument(tm.GenerateID(documentPath)), nil
}

// CreateResource creates a new resource file with the given content as a child of the given parent section
func (tm *TreeManager) CreateResource(parentSectionID string, resourceName string, content io.Reader) (*Resource, error) {
	tm.fsLock.Lock()
	defer tm.fsLock.Unlock()

	resourcePath, err := tm.newChildPath(parentSectionID, resourceName, false)
	if err != nil {
		return nil, err
	}
	dst, err := os.OpenFile(resourcePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	_, err = io.Copy(dst, content)
	closeErr := dst.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(resourcePath)
		return nil, err
	}
	tm.CreateItemTree()
	return tm.GetResource(tm.GenerateID(resourcePath)), nil
}

// ReplaceResource replaces the content of a resource. The file is replaced atomically, so
// readers see the old or the new content.
func (tm *TreeManager) ReplaceResource(id string, content io.Reader) (*Resource, error) {
	tm.fsLock.Lock()
	defer tm.fsLock.Unlock()

	r := tm.GetResource(id)
	if r == nil {
		return nil, fmt.Errorf("%w: resource %s", ErrNotFound, id)
	}
	if err := WriteFileDurable(r.Path, content); err != nil {
		return nil, err
	}
	tm.CreateItemTree()
	return tm.GetResource(id), nil
}

// ItemPath returns the path of the item with the given id and type, or "" if there is none
func (tm *TreeManager) ItemPath(id string, itemType string) string {
	switch itemType {
	case TypeSection:
		if s := tm.GetSection(id); s != nil {
			return s.Path
		}
	case TypeDocument:
		if d := tm.GetDocument(id); d != nil {
			return d.Path
		}
	case TypeResource:
		if r := tm.GetResource(id); r != nil {
			return r.Path
		}
	}
	return ""
}

// DeleteItem deletes a file/folder with the given ID and type from disk.
// It returns false if no item with the given id and type exists.
func (tm *TreeManager) DeleteItem(id string, itemType string) (bool, error) {
	return tm.DeleteItemIf(id, itemType, nil)
}

// DeleteItemIf is DeleteItem with a condition: check (nil for none) gets the absolute path of the
// item under the tree lock, so nothing writes the item in between, and an error from it deletes
// nothing and is returned.
func (tm *TreeManager) DeleteItemIf(id string, itemType string, check func(absPath string) error) (bool, error) {
	tm.fsLock.Lock()
	defer tm.fsLock.Unlock()

	if itemType == TypeSection && id == RootSectionID {
		return false, fmt.Errorf("%w: the root section cannot be deleted", ErrInvalidName)
	}
	path := tm.ItemPath(id, itemType)
	if path == "" {
		return false, nil
	}
	if check != nil {
		if err := check(path); err != nil {
			return false, err
		}
	}

	if err := os.RemoveAll(path); err != nil {
		return false, err
	}
	tm.CreateItemTree()
	return true, nil
}

// SectionIndexDocument returns the index document of a section (index.md, else README.md), or nil
func SectionIndexDocument(s *Section) *Document {
	var readme *Document
	for _, d := range s.Documents {
		switch d.Name + MarkdownFileExtension {
		case "index.md":
			return d
		case "README.md":
			readme = d
		}
	}
	return readme
}
