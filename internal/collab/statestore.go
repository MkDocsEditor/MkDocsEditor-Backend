package collab

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
)

const (
	stateDocumentsDir = "documents"
	stateDeletedDir   = "deleted"
	stateDocSuffix    = ".automerge"
	stateMetaSuffix   = ".json"
	// stateAuthorshipSuffix is the authorship snapshot. It can be recomputed from the document,
	// so not having one is never an error.
	stateAuthorshipSuffix = ".authorship"
)

// DocumentMeta is the sidecar of a saved Automerge document
type DocumentMeta struct {
	// UUID is the stable internal id of the document state
	UUID string `json:"uuid"`
	// Path of the markdown file relative to the docs folder, slash separated
	Path string `json:"path"`
	// Epoch identifies the lineage of the Automerge document
	Epoch string `json:"epoch"`
	// DiskBaseHeads are the heads of the document whose text was last read from or written to disk
	DiskBaseHeads []string `json:"diskBaseHeads"`
	// LastChange is the time of the last change by a user
	LastChange time.Time `json:"lastChange"`
	// LastPositions holds where accounts last were in this document, by account id.
	// Cursors are only valid in their epoch, and a new epoch has a new meta.
	LastPositions map[string]LastPosition `json:"lastPositions,omitempty"`
	// Ghosts are the client instances that left recently, by instance id. They are saved because
	// a document unloads when its last connection leaves.
	Ghosts map[string]InstanceGhost `json:"ghosts,omitempty"`
	// AdoptedBy and AdoptedHeads are set for a page created offline: the account that registered
	// it and the heads of the document the server adopted. A repeated registration of the page
	// by that account is answered from them, see docs/offline-resources.md section 7.
	AdoptedBy    string   `json:"adoptedBy,omitempty"`
	AdoptedHeads []string `json:"adoptedHeads,omitempty"`
}

// InstanceGhost is where a client instance was when it left
type InstanceGhost struct {
	AccountID     string          `json:"accountId"`
	DeviceName    string          `json:"deviceName,omitempty"`
	InstanceColor string          `json:"instanceColor,omitempty"`
	Selections    json.RawMessage `json:"selections"`
	Viewport      json.RawMessage `json:"viewport,omitempty"`
	LeftAt        time.Time       `json:"leftAt"`
}

// LastPosition is the last non-empty selections and the last viewport of an account in a document
type LastPosition struct {
	Selections json.RawMessage `json:"selections"`
	Viewport   json.RawMessage `json:"viewport,omitempty"`
	Time       time.Time       `json:"time"`
}

// StateStore persists Automerge documents outside the docs folder.
//
//	<dir>/documents/<uuid>.automerge   Automerge save()
//	<dir>/documents/<uuid>.json        DocumentMeta
//	<dir>/documents/<uuid>.authorship  authorship snapshot, optional
//	<dir>/documents/deleted/...        state of deleted documents
//
// State files are never deleted: corrupt files are renamed, deleted documents are moved.
type StateStore struct {
	dir string

	lock sync.Mutex
	// active documents: path -> meta
	index map[string]*DocumentMeta
	// deleted documents: path -> meta (the most recently deleted one)
	deleted map[string]*DocumentMeta
}

// NewStateStore opens (and creates) the state directory and indexes the saved documents
func NewStateStore(dir string) (*StateStore, error) {
	s := &StateStore{
		dir:     dir,
		index:   map[string]*DocumentMeta{},
		deleted: map[string]*DocumentMeta{},
	}
	if err := os.MkdirAll(filepath.Join(dir, stateDocumentsDir, stateDeletedDir), 0o750); err != nil {
		return nil, err
	}
	if err := s.scan(filepath.Join(dir, stateDocumentsDir), s.index); err != nil {
		return nil, err
	}
	if err := s.scan(filepath.Join(dir, stateDocumentsDir, stateDeletedDir), s.deleted); err != nil {
		return nil, err
	}
	return s, nil
}

// Dir returns the state directory
func (s *StateStore) Dir() string {
	return s.dir
}

func (s *StateStore) scan(dir string, into map[string]*DocumentMeta) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), stateMetaSuffix) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return err
		}
		var meta DocumentMeta
		if err = json.Unmarshal(data, &meta); err != nil || meta.UUID == "" || meta.Path == "" {
			log.Printf("Ignoring invalid state sidecar %s: %v", e.Name(), err)
			continue
		}
		if existing, ok := into[meta.Path]; ok {
			// keep the newer one, the other stays on disk untouched
			if existing.LastChange.After(meta.LastChange) {
				continue
			}
		}
		m := meta
		into[meta.Path] = &m
	}
	return nil
}

func (s *StateStore) docFile(dir string, uuid string) string {
	return filepath.Join(dir, uuid+stateDocSuffix)
}

func (s *StateStore) metaFile(dir string, uuid string) string {
	return filepath.Join(dir, uuid+stateMetaSuffix)
}

func (s *StateStore) authorshipFile(dir string, uuid string) string {
	return filepath.Join(dir, uuid+stateAuthorshipSuffix)
}

// LoadAuthorship returns the authorship snapshot of an active document, nil if it has none
func (s *StateStore) LoadAuthorship(uuid string) ([]byte, error) {
	s.lock.Lock()
	defer s.lock.Unlock()
	data, err := os.ReadFile(s.authorshipFile(s.activeDir(), uuid))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

// SaveAuthorship writes the authorship snapshot of a document. It does nothing if the document was
// deleted or got a new epoch since, so a job that finishes late leaves no file behind.
func (s *StateStore) SaveAuthorship(uuid string, data []byte) error {
	s.lock.Lock()
	defer s.lock.Unlock()
	for _, meta := range s.index {
		if meta.UUID == uuid {
			return wiki.WriteFile(s.authorshipFile(s.activeDir(), uuid), data)
		}
	}
	return nil
}

func (s *StateStore) activeDir() string {
	return filepath.Join(s.dir, stateDocumentsDir)
}

func (s *StateStore) deletedDir() string {
	return filepath.Join(s.dir, stateDocumentsDir, stateDeletedDir)
}

// Load returns the meta and the saved document of the given path, or nil if there is none
func (s *StateStore) Load(relPath string) (*DocumentMeta, []byte, error) {
	s.lock.Lock()
	defer s.lock.Unlock()
	meta, ok := s.index[relPath]
	if !ok {
		return nil, nil, nil
	}
	data, err := os.ReadFile(s.docFile(s.activeDir(), meta.UUID))
	if err != nil {
		return copyMeta(meta), nil, err
	}
	return copyMeta(meta), data, nil
}

// Meta returns a copy of the meta of the active document at relPath, or nil
func (s *StateStore) Meta(relPath string) *DocumentMeta {
	s.lock.Lock()
	defer s.lock.Unlock()
	if meta, ok := s.index[relPath]; ok {
		return copyMeta(meta)
	}
	return nil
}

// ByUUID returns a copy of the meta of the active document with the given uuid, or nil
func (s *StateStore) ByUUID(uuid string) *DocumentMeta {
	s.lock.Lock()
	defer s.lock.Unlock()
	for _, meta := range s.index {
		if meta.UUID == uuid {
			return copyMeta(meta)
		}
	}
	return nil
}

// UUIDExists reports whether a state with the uuid exists, active or deleted (also a deleted
// one that a later delete at the same path replaced in the index), or was marked corrupt
func (s *StateStore) UUIDExists(uuid string) bool {
	if uuid == "" || strings.ContainsAny(uuid, `*?[]\/.`) {
		return false
	}
	s.lock.Lock()
	defer s.lock.Unlock()
	for _, dir := range []string{s.activeDir(), s.deletedDir()} {
		// the state, its meta, its authorship and corrupt copies all start with the uuid
		if matches, err := filepath.Glob(filepath.Join(dir, uuid+".*")); err != nil {
			log.Printf("Unable to look for the state %s: %v", uuid, err)
		} else if len(matches) > 0 {
			return true
		}
	}
	return false
}

// Discard removes the state of a page the server adopted a moment ago and whose state or file
// could not be written. It is the only case in which state files are deleted: the client still
// has the page and registers it again.
func (s *StateStore) Discard(meta *DocumentMeta) error {
	s.lock.Lock()
	defer s.lock.Unlock()
	if current, ok := s.index[meta.Path]; ok && current.UUID == meta.UUID {
		delete(s.index, meta.Path)
	}
	for _, f := range []func(string, string) string{s.docFile, s.metaFile, s.authorshipFile} {
		if err := os.Remove(f(s.activeDir(), meta.UUID)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// RestoreDeleted moves the state of a deleted document with the given path back.
// It returns false if there is none.
func (s *StateStore) RestoreDeleted(relPath string) (bool, error) {
	s.lock.Lock()
	defer s.lock.Unlock()
	meta, ok := s.deleted[relPath]
	if !ok {
		return false, nil
	}
	if _, exists := s.index[relPath]; exists {
		return false, nil
	}
	for _, f := range []func(string, string) string{s.docFile, s.metaFile} {
		if err := os.Rename(f(s.deletedDir(), meta.UUID), f(s.activeDir(), meta.UUID)); err != nil {
			return false, err
		}
	}
	if err := os.Rename(s.authorshipFile(s.deletedDir(), meta.UUID), s.authorshipFile(s.activeDir(), meta.UUID)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("Unable to restore the authorship snapshot of %s: %v", relPath, err)
	}
	delete(s.deleted, relPath)
	s.index[relPath] = meta
	return true, nil
}

// Save writes the document and its meta
func (s *StateStore) Save(meta *DocumentMeta, doc []byte) error {
	s.lock.Lock()
	defer s.lock.Unlock()
	if err := wiki.WriteFile(s.docFile(s.activeDir(), meta.UUID), doc); err != nil {
		return err
	}
	if err := s.writeMeta(s.activeDir(), meta); err != nil {
		return err
	}
	s.index[meta.Path] = copyMeta(meta)
	return nil
}

// SaveMeta writes only the meta of a saved document. It does nothing if the document was
// deleted or moved since, so it cannot bring back a sidecar.
func (s *StateStore) SaveMeta(meta *DocumentMeta) error {
	s.lock.Lock()
	defer s.lock.Unlock()
	current, ok := s.index[meta.Path]
	if !ok || current.UUID != meta.UUID {
		return nil
	}
	if err := s.writeMeta(s.activeDir(), meta); err != nil {
		return err
	}
	s.index[meta.Path] = copyMeta(meta)
	return nil
}

func (s *StateStore) writeMeta(dir string, meta *DocumentMeta) error {
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	return wiki.WriteFile(s.metaFile(dir, meta.UUID), data)
}

// Move updates the path of the document at oldPath, or of every document below it for a folder
func (s *StateStore) Move(oldPath string, newPath string) error {
	s.lock.Lock()
	defer s.lock.Unlock()
	for p, meta := range s.index {
		moved, ok := wiki.MovePath(p, oldPath, newPath)
		if !ok {
			continue
		}
		updated := copyMeta(meta)
		updated.Path = moved
		if err := s.writeMeta(s.activeDir(), updated); err != nil {
			return err
		}
		delete(s.index, p)
		s.index[moved] = updated
	}
	return nil
}

// Archive moves the state of the document at relPath, or of every document below it for a
// folder, into the deleted folder
func (s *StateStore) Archive(relPath string) error {
	s.lock.Lock()
	defer s.lock.Unlock()
	for p, meta := range s.index {
		if !wiki.IsInside(p, relPath) {
			continue
		}
		for _, f := range []func(string, string) string{s.docFile, s.metaFile, s.authorshipFile} {
			if err := os.Rename(f(s.activeDir(), meta.UUID), f(s.deletedDir(), meta.UUID)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		delete(s.index, p)
		s.deleted[p] = meta
	}
	return nil
}

// MarkCorrupt renames the state of a document that cannot be loaded and forgets it
func (s *StateStore) MarkCorrupt(meta *DocumentMeta) error {
	s.lock.Lock()
	defer s.lock.Unlock()
	suffix := ".corrupt-" + time.Now().UTC().Format("20060102T150405Z")
	for _, f := range []func(string, string) string{s.docFile, s.metaFile, s.authorshipFile} {
		name := f(s.activeDir(), meta.UUID)
		if err := os.Rename(name, name+suffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	delete(s.index, meta.Path)
	return nil
}

func copyMeta(m *DocumentMeta) *DocumentMeta {
	c := *m
	c.DiskBaseHeads = append([]string(nil), m.DiskBaseHeads...)
	c.AdoptedHeads = append([]string(nil), m.AdoptedHeads...)
	c.LastPositions = maps.Clone(m.LastPositions)
	c.Ghosts = maps.Clone(m.Ghosts)
	return &c
}

// newRandomID returns 16 random bytes as hex
func newRandomID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// CheckStateDir checks that the state directory is not inside the docs folder
func CheckStateDir(stateDir string, docsDir string) error {
	rel, err := filepath.Rel(docsDir, stateDir)
	if err != nil {
		return err
	}
	if filepath.IsLocal(rel) {
		return fmt.Errorf("the state directory %s must not be inside the docs folder %s", stateDir, docsDir)
	}
	return nil
}

// ExcludeFromGit adds the state directory to .git/info/exclude of the repository in projectPath,
// if there is one and the state directory is inside it
func ExcludeFromGit(projectPath string, stateDir string) error {
	gitDir := filepath.Join(projectPath, ".git")
	if info, err := os.Stat(gitDir); err != nil || !info.IsDir() {
		return nil
	}
	rel, err := filepath.Rel(projectPath, stateDir)
	if err != nil || !filepath.IsLocal(rel) {
		return nil
	}
	pattern := "/" + filepath.ToSlash(rel) + "/"
	excludeFile := filepath.Join(gitDir, "info", "exclude")
	existing, err := os.ReadFile(excludeFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for line := range strings.SplitSeq(string(existing), "\n") {
		if strings.TrimSpace(line) == pattern {
			return nil
		}
	}
	if err = os.MkdirAll(filepath.Dir(excludeFile), 0o750); err != nil {
		return err
	}
	content := string(existing)
	if content != "" && !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	content += "# MkDocsEditor backend state\n" + pattern + "\n"
	return wiki.WriteFile(excludeFile, []byte(content))
}
