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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/configuration"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/itemids"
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
	// registry gives every item its stable id, see docs/stable-ids.md
	registry *itemids.Registry
	// afterDiskChange runs between the disk change of a create or delete and its registry
	// update, for tests (SetAfterDiskChange)
	afterDiskChange func()
	// tree is the current snapshot, nil before the first build
	tree *treeSnapshot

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

// treeSnapshot is one immutable tree with its items by id and by path relative to the docs folder
type treeSnapshot struct {
	root       *Section
	sections   map[string]*Section
	documents  map[string]*Document
	resources  map[string]*Resource
	sectionAt  map[string]*Section
	documentAt map[string]*Document
	resourceAt map[string]*Resource
}

// newTreeSnapshot indexes a tree
func newTreeSnapshot(root *Section) *treeSnapshot {
	t := &treeSnapshot{
		root:       root,
		sections:   map[string]*Section{},
		documents:  map[string]*Document{},
		resources:  map[string]*Resource{},
		sectionAt:  map[string]*Section{},
		documentAt: map[string]*Document{},
		resourceAt: map[string]*Resource{},
	}
	for s := range root.Walk() {
		t.sections[s.ID] = s
		t.sectionAt[s.RelPath] = s
		for _, d := range s.Documents {
			t.documents[d.ID] = d
			t.documentAt[d.RelPath] = d
		}
		for _, r := range s.Resources {
			t.resources[r.ID] = r
			t.resourceAt[r.RelPath] = r
		}
	}
	return t
}

// NewTreeManager creates a TreeManager for the configured docs path with the item registry,
// which must be open (and seeded) already. It has no tree until the first CreateItemTree.
func NewTreeManager(mkdocs configuration.MkDocsConfiguration, registry *itemids.Registry) *TreeManager {
	return &TreeManager{
		rootPath: filepath.Clean(mkdocs.DocsPath),
		mkdocs:   mkdocs,
		registry: registry,
	}
}

// Registry returns the item registry
func (tm *TreeManager) Registry() *itemids.Registry {
	return tm.registry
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

// Root returns the current snapshot of the tree, nil before the first build
func (tm *TreeManager) Root() *Section {
	if t := tm.snapshot(); t != nil {
		return t.root
	}
	return nil
}

// snapshot returns the current tree snapshot, nil before the first build
func (tm *TreeManager) snapshot() *treeSnapshot {
	tm.lock.RLock()
	defer tm.lock.RUnlock()
	return tm.tree
}

// CreateItemTree traverses the docs directory and puts all files into a new tree snapshot
func (tm *TreeManager) CreateItemTree() {
	tm.buildLock.Lock()
	defer tm.buildLock.Unlock()

	tm.build++
	root := tm.scanTree()
	ids := tm.registry.Reconcile(Entries(root))
	setIDs(root, ids)
	setSectionIndexes(root)
	tm.meta.prune(tm.build)

	snapshot := newTreeSnapshot(root)
	tm.lock.Lock()
	var oldTree *Section
	if tm.tree != nil {
		oldTree = tm.tree.root
	}
	tm.tree = snapshot
	tm.lock.Unlock()

	tm.listenerLock.Lock()
	listeners := slices.Clone(tm.listeners)
	tm.listenerLock.Unlock()
	for _, l := range listeners {
		l(oldTree, root)
	}
}

// scanTree walks the docs folder into a tree without ids. Caller holds buildLock.
func (tm *TreeManager) scanTree() *Section {
	ignore := tm.newIgnoreMatcher()
	parent, name := filepath.Split(tm.rootPath)
	root := tm.createSectionForTree(parent, name)
	root.ID = RootSectionID
	tm.populateItemTree(root, root.Path, ignore)
	return root
}

// ScanEntries walks the docs folder and returns its items, for seeding the registry
func (tm *TreeManager) ScanEntries() []itemids.Entry {
	tm.buildLock.Lock()
	defer tm.buildLock.Unlock()
	return Entries(tm.scanTree())
}

// Entries lists the items of a tree for the registry
func Entries(root *Section) []itemids.Entry {
	var entries []itemids.Entry
	for s := range root.Walk() {
		entries = append(entries, itemids.Entry{Path: s.RelPath, Type: TypeSection})
		for _, d := range s.Documents {
			entries = append(entries, itemids.Entry{Path: d.RelPath, Type: TypeDocument})
		}
		for _, r := range s.Resources {
			entries = append(entries, itemids.Entry{Path: r.RelPath, Type: TypeResource})
		}
	}
	return entries
}

// setIDs sets the ids of a tree from the ids of its paths
func setIDs(root *Section, ids map[string]string) {
	for s := range root.Walk() {
		s.ID = ids[s.RelPath]
		for _, d := range s.Documents {
			d.ID = ids[d.RelPath]
		}
		for _, r := range s.Resources {
			r.ID = ids[r.RelPath]
		}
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
			subSection := tm.createSectionForTree(path, f.Name())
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

// creates a section object for storing in the tree
func (tm *TreeManager) createSectionForTree(path string, name string) *Section {
	sectionPath := filepath.Join(path, name)
	return &Section{
		Type:        TypeSection,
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

// GetSection returns the section with the given id, or nil
func (tm *TreeManager) GetSection(id string) *Section {
	if t := tm.snapshot(); t != nil {
		return t.sections[id]
	}
	return nil
}

// GetDocument returns the document with the given id, or nil
func (tm *TreeManager) GetDocument(id string) *Document {
	if t := tm.snapshot(); t != nil {
		return t.documents[id]
	}
	return nil
}

// GetResource returns the resource with the given id, or nil
func (tm *TreeManager) GetResource(id string) *Resource {
	if t := tm.snapshot(); t != nil {
		return t.resources[id]
	}
	return nil
}

// SectionAt returns the section at a path relative to the docs folder ("" is the root), or nil
func (tm *TreeManager) SectionAt(relPath string) *Section {
	if t := tm.snapshot(); t != nil {
		return t.sectionAt[relPath]
	}
	return nil
}

// DocumentAt returns the document at a path relative to the docs folder, or nil
func (tm *TreeManager) DocumentAt(relPath string) *Document {
	if t := tm.snapshot(); t != nil {
		return t.documentAt[relPath]
	}
	return nil
}

// ResourceAt returns the resource at a path relative to the docs folder, or nil
func (tm *TreeManager) ResourceAt(relPath string) *Resource {
	if t := tm.snapshot(); t != nil {
		return t.resourceAt[relPath]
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

// WriteNewItem writes a new item through the item registry: it announces the item at relPath
// with the id (itemids.NewID for a server creation, the client's id for a reservation) before
// write touches the disk, so a tree build in between gives the item that id, and ends the
// announcement afterwards. origin is itemids.OriginServer or itemids.OriginReservation,
// accountID the account of a reservation. Caller holds fsLock. See docs/stable-ids.md section 4.
func (tm *TreeManager) WriteNewItem(itemType string, relPath string, id string, origin string, accountID string, write func() error) error {
	op, err := tm.registry.BeginCreate(itemType, relPath, id, origin, accountID)
	if err != nil {
		return err
	}
	defer func() {
		// a panic must not leave the op behind: ops do not expire while the server runs
		if p := recover(); p != nil {
			tm.registry.Cancel(op)
			panic(p)
		}
	}()
	if err = write(); err != nil {
		tm.registry.Cancel(op)
		return err
	}
	if tm.afterDiskChange != nil {
		tm.afterDiskChange()
	}
	if err = tm.registry.Finish(op); err != nil {
		// the item is there: the next build gives it a new id
		log.Printf("Unable to record the id of the new item %s: %v", relPath, err)
	}
	return nil
}

// WithBuildLock runs f with the build lock held, so no tree build runs at the same time. Lock
// order: fsLock, then the build lock, then the registry.
func (tm *TreeManager) WithBuildLock(f func()) {
	tm.buildLock.Lock()
	defer tm.buildLock.Unlock()
	f()
}

// SetAfterDiskChange sets a function that runs between the disk change of a create or delete
// and its registry update, with fsLock held. For tests: a tree build there must keep the ids.
func (tm *TreeManager) SetAfterDiskChange(f func()) {
	tm.afterDiskChange = f
}

// createItem is WriteNewItem for a creation of the server. Caller holds fsLock.
func (tm *TreeManager) createItem(itemType string, absPath string, write func() error) error {
	return tm.WriteNewItem(itemType, tm.relPath(absPath), itemids.NewID(), itemids.OriginServer, "", write)
}

// CreateSection creates a new section with the given name as a child of the given parent section
func (tm *TreeManager) CreateSection(parentSectionID string, sectionName string) (*Section, error) {
	tm.fsLock.Lock()
	defer tm.fsLock.Unlock()

	sectionPath, err := tm.newChildPath(parentSectionID, sectionName, true)
	if err != nil {
		return nil, err
	}
	if err = tm.createItem(TypeSection, sectionPath, func() error { return os.Mkdir(sectionPath, 0o755) }); err != nil {
		return nil, err
	}
	tm.CreateItemTree()
	return tm.SectionAt(tm.relPath(sectionPath)), nil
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
	err = tm.createItem(TypeDocument, documentPath, func() error {
		f, err := os.OpenFile(documentPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		// the front matter is a convenience: if it cannot be written, the document stays empty
		if _, err = f.WriteString(NewPageText(tm.relPath(documentPath))); err != nil {
			log.Printf("Unable to write the front matter of the new document %s: %v", documentName, err)
		}
		return f.Close()
	})
	if err != nil {
		return nil, err
	}
	tm.CreateItemTree()
	return tm.DocumentAt(tm.relPath(documentPath)), nil
}

// CreateResource creates a new resource file with the given content as a child of the given parent section
func (tm *TreeManager) CreateResource(parentSectionID string, resourceName string, content io.Reader) (*Resource, error) {
	tm.fsLock.Lock()
	defer tm.fsLock.Unlock()

	resourcePath, err := tm.newChildPath(parentSectionID, resourceName, false)
	if err != nil {
		return nil, err
	}
	err = tm.createItem(TypeResource, resourcePath, func() error {
		dst, err := os.OpenFile(resourcePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		_, err = io.Copy(dst, content)
		closeErr := dst.Close()
		if err == nil {
			err = closeErr
		}
		if err != nil {
			_ = os.Remove(resourcePath)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	tm.CreateItemTree()
	return tm.ResourceAt(tm.relPath(resourcePath)), nil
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

	// the ids of the item and everything below it become tombstones at once, see
	// docs/stable-ids.md section 4
	op, err := tm.registry.BeginDelete(itemType, tm.relPath(path))
	if err != nil {
		return false, err
	}
	if err = os.RemoveAll(path); err != nil {
		tm.registry.Cancel(op)
		return false, err
	}
	if tm.afterDiskChange != nil {
		tm.afterDiskChange()
	}
	if err = tm.registry.Finish(op); err != nil {
		log.Printf("Unable to record the deletion of %s in the item registry: %v", path, err)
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
