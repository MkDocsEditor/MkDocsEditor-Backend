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
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/itemids"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
)

const (
	stateDocumentsDir = "documents"
	stateDeletedDir   = "deleted"
	stateArchiveDir   = "archive"
	stateDocSuffix    = ".automerge"
	stateMetaSuffix   = ".json"
	// stateNextSuffix marks the files of a compaction that is being committed, see
	// CommitCompaction
	stateNextSuffix = ".next"
	// stateAuthorshipSuffix is the authorship snapshot. It can be recomputed from the document,
	// so not having one is never an error.
	stateAuthorshipSuffix = ".authorship"
)

// DocumentMeta is the sidecar of a saved Automerge document
type DocumentMeta struct {
	// UUID is the stable internal id of the document state
	UUID string `json:"uuid"`
	// ItemID is the id of the document item the state belongs to, see docs/stable-ids.md
	// section 10. A state comes back only for the item with this id. Empty for a state that
	// belongs to no item.
	ItemID string `json:"itemId,omitempty"`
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
	// AdoptedEpoch is the epoch the adopted heads belong to: a compaction may have started
	// another epoch since. Empty for states adopted before it was recorded: then Epoch.
	AdoptedEpoch string `json:"adoptedEpoch,omitempty"`
	// PreviousEpochs are the epochs that compactions replaced, oldest first. A client of one of
	// them holds this document, see docs/sync-protocol.md "History size and compaction".
	PreviousEpochs []string `json:"previousEpochs,omitempty"`
	// CompactedAt is the time of the last compaction
	CompactedAt time.Time `json:"compactedAt,omitzero"`
	// Operations is the number of operations of the saved state, as the pre-load scan counts
	// them. 0 means not counted yet.
	Operations int64 `json:"operations,omitempty"`
	// TransferMarkers caches the hash of the last transfer marker of each previous epoch whose
	// changes were carried over into this document. The document itself is the truth.
	TransferMarkers map[string]string `json:"transferMarkers,omitempty"`
}

// HasEpoch reports whether a client holding the epoch holds this document: the current epoch
// or one that a compaction replaced
func (m *DocumentMeta) HasEpoch(epoch string) bool {
	return epoch != "" && (epoch == m.Epoch || slices.Contains(m.PreviousEpochs, epoch))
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
//	<dir>/documents/archive/...        epochs that compactions replaced, see archive.go
//
// State files are never deleted: corrupt files are renamed, deleted documents are moved. The
// exceptions are archives after their retention and the state of an adoption that failed.
type StateStore struct {
	dir string

	lock sync.Mutex
	// generations counts the writes of the state of each uuid, so a compaction can tell that
	// nothing changed while it built the new epoch
	generations map[string]uint64
	// active documents: path -> meta
	index map[string]*DocumentMeta
	// deleted documents: path -> every deleted state of the path, newest last
	deleted map[string][]*DocumentMeta
}

// NewStateStore opens (and creates) the state directory and indexes the saved documents
func NewStateStore(dir string) (*StateStore, error) {
	s := &StateStore{
		dir:         dir,
		index:       map[string]*DocumentMeta{},
		deleted:     map[string][]*DocumentMeta{},
		generations: map[string]uint64{},
	}
	if err := os.MkdirAll(filepath.Join(dir, stateDocumentsDir, stateDeletedDir), 0o750); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(dir, stateDocumentsDir, stateArchiveDir), 0o750); err != nil {
		return nil, err
	}
	// a compaction cut off by a crash is finished or dropped before anything is indexed
	if err := s.recoverCompactions(); err != nil {
		return nil, err
	}
	if err := s.scan(filepath.Join(dir, stateDocumentsDir), func(meta *DocumentMeta) {
		if existing, ok := s.index[meta.Path]; ok && existing.LastChange.After(meta.LastChange) {
			// keep the newer one, the other stays on disk untouched
			return
		}
		s.index[meta.Path] = meta
	}); err != nil {
		return nil, err
	}
	if err := s.scan(filepath.Join(dir, stateDocumentsDir, stateDeletedDir), func(meta *DocumentMeta) {
		s.addDeletedLocked(meta)
	}); err != nil {
		return nil, err
	}
	if err := s.cleanupArchives(); err != nil {
		return nil, err
	}
	return s, nil
}

// bumpLocked records a write of the state of a uuid. Caller holds lock.
func (s *StateStore) bumpLocked(uuid string) {
	s.generations[uuid]++
}

// Generation returns the number of writes of the state of a uuid since the start
func (s *StateStore) Generation(uuid string) uint64 {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.generations[uuid]
}

// MaxOperations returns the largest operation count of an active document
func (s *StateStore) MaxOperations() int64 {
	s.lock.Lock()
	defer s.lock.Unlock()
	var most int64
	for _, meta := range s.index {
		most = max(most, meta.Operations)
	}
	return most
}

// Metas returns copies of the metas of all active documents
func (s *StateStore) Metas() []*DocumentMeta {
	s.lock.Lock()
	defer s.lock.Unlock()
	out := make([]*DocumentMeta, 0, len(s.index))
	for _, meta := range s.index {
		out = append(out, copyMeta(meta))
	}
	return out
}

// DeletedByUUID returns a copy of the meta of the deleted document with the given uuid, or nil
func (s *StateStore) DeletedByUUID(uuid string) *DocumentMeta {
	s.lock.Lock()
	defer s.lock.Unlock()
	for _, states := range s.deleted {
		for _, meta := range states {
			if meta.UUID == uuid {
				return copyMeta(meta)
			}
		}
	}
	return nil
}

// Dir returns the state directory
func (s *StateStore) Dir() string {
	return s.dir
}

func (s *StateStore) scan(dir string, add func(meta *DocumentMeta)) error {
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
		m := meta
		add(&m)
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
func (s *StateStore) SaveAuthorship(uuid string, epoch string, data []byte) error {
	s.lock.Lock()
	defer s.lock.Unlock()
	for _, meta := range s.index {
		if meta.UUID == uuid && meta.Epoch == epoch {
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
	s.bumpLocked(meta.UUID)
	s.removeLeftoverMetaLocked(meta.UUID, s.activeDir())
	for _, f := range []func(string, string) string{s.docFile, s.metaFile, s.authorshipFile} {
		if err := os.Remove(f(s.activeDir(), meta.UUID)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// RestoreDeleted moves the newest deleted state of the path that belongs to the item back. It
// returns false if there is none, or if an active state is at the path.
func (s *StateStore) RestoreDeleted(relPath string, itemID string) (bool, error) {
	s.lock.Lock()
	defer s.lock.Unlock()
	if itemID == "" {
		return false, nil
	}
	if _, exists := s.index[relPath]; exists {
		return false, nil
	}
	states := s.deleted[relPath]
	i := -1
	for j := len(states) - 1; j >= 0; j-- {
		if states[j].ItemID == itemID {
			i = j
			break
		}
	}
	if i < 0 {
		return false, nil
	}
	meta := states[i]
	for _, f := range []func(string, string) string{s.docFile, s.metaFile} {
		if err := os.Rename(f(s.deletedDir(), meta.UUID), f(s.activeDir(), meta.UUID)); err != nil {
			return false, err
		}
	}
	if err := os.Rename(s.authorshipFile(s.deletedDir(), meta.UUID), s.authorshipFile(s.activeDir(), meta.UUID)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("Unable to restore the authorship snapshot of %s: %v", relPath, err)
	}
	s.deleted[relPath] = slices.Delete(states, i, i+1)
	if len(s.deleted[relPath]) == 0 {
		delete(s.deleted, relPath)
	}
	s.index[relPath] = meta
	s.bumpLocked(meta.UUID)
	return true, nil
}

// Hints returns the active and the deleted states for seeding the item registry
func (s *StateStore) Hints() (active []itemids.StateHint, deleted []itemids.StateHint) {
	s.lock.Lock()
	defer s.lock.Unlock()
	for _, meta := range s.index {
		active = append(active, itemids.StateHint{UUID: meta.UUID, Path: meta.Path, ItemID: meta.ItemID, Time: meta.LastChange})
	}
	for _, states := range s.deleted {
		for _, meta := range states {
			deleted = append(deleted, itemids.StateHint{UUID: meta.UUID, Path: meta.Path, ItemID: meta.ItemID, Time: meta.LastChange})
		}
	}
	return active, deleted
}

// SetItemIDs writes the item ids of states, by uuid ("" removes the item id)
func (s *StateStore) SetItemIDs(ids map[string]string) error {
	s.lock.Lock()
	defer s.lock.Unlock()
	for _, meta := range s.index {
		if id, ok := ids[meta.UUID]; ok && meta.ItemID != id {
			meta.ItemID = id
			if err := s.writeMeta(s.activeDir(), meta); err != nil {
				return err
			}
		}
	}
	for _, states := range s.deleted {
		for _, meta := range states {
			if id, ok := ids[meta.UUID]; ok && meta.ItemID != id {
				meta.ItemID = id
				if err := s.writeMeta(s.deletedDir(), meta); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// Active returns copies of the metas of all active states
func (s *StateStore) Active() []*DocumentMeta {
	s.lock.Lock()
	defer s.lock.Unlock()
	out := make([]*DocumentMeta, 0, len(s.index))
	for _, meta := range s.index {
		out = append(out, copyMeta(meta))
	}
	return out
}

// Save writes the document and its meta
func (s *StateStore) Save(meta *DocumentMeta, doc []byte) error {
	s.lock.Lock()
	defer s.lock.Unlock()
	s.bumpLocked(meta.UUID)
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
	s.bumpLocked(meta.UUID)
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
	name := s.metaFile(dir, meta.UUID)
	if err = wiki.WriteFile(name, data); err != nil {
		return err
	}
	// a compaction whose meta could not be renamed left it (CommitCompaction): the next start
	// must not put that older meta back
	s.removeLeftoverMetaLocked(meta.UUID, dir)
	return nil
}

// removeLeftoverMetaLocked removes the new meta a compaction could not rename
// (<uuid>.json.next), so the next start cannot put it back over a later meta or revive a page
// that is gone. Compactions only run on uuids that may name an archive. Caller holds s.lock.
func (s *StateStore) removeLeftoverMetaLocked(uuid string, dir string) {
	if !archivePart.MatchString(uuid) {
		return
	}
	name := filepath.Join(dir, uuid+stateMetaSuffix+stateNextSuffix)
	if err := os.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("Unable to remove the leftover %s: %v", name, err)
	}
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
		s.bumpLocked(meta.UUID)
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
	return s.archive(func(p string) bool { return wiki.IsInside(p, relPath) })
}

// ArchiveOne moves the state of the document at relPath into the deleted folder, not those below
func (s *StateStore) ArchiveOne(relPath string) error {
	return s.archive(func(p string) bool { return p == relPath })
}

func (s *StateStore) archive(match func(p string) bool) error {
	s.lock.Lock()
	defer s.lock.Unlock()
	for p, meta := range s.index {
		if !match(p) {
			continue
		}
		s.bumpLocked(meta.UUID)
		s.removeLeftoverMetaLocked(meta.UUID, s.activeDir())
		for _, f := range []func(string, string) string{s.docFile, s.metaFile, s.authorshipFile} {
			if err := os.Rename(f(s.activeDir(), meta.UUID), f(s.deletedDir(), meta.UUID)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		delete(s.index, p)
		s.addDeletedLocked(meta)
	}
	return nil
}

// addDeletedLocked adds a deleted state to the states of its path, which stay ordered by their
// last change, oldest first, so the newest is last. Caller holds lock.
func (s *StateStore) addDeletedLocked(meta *DocumentMeta) {
	states := s.deleted[meta.Path]
	i := sort.Search(len(states), func(i int) bool { return states[i].LastChange.After(meta.LastChange) })
	s.deleted[meta.Path] = slices.Insert(states, i, meta)
}

// MarkCorrupt renames the state of a document that cannot be loaded and forgets it
func (s *StateStore) MarkCorrupt(meta *DocumentMeta) error {
	s.lock.Lock()
	defer s.lock.Unlock()
	s.bumpLocked(meta.UUID)
	s.removeLeftoverMetaLocked(meta.UUID, s.activeDir())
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
	c.PreviousEpochs = slices.Clone(m.PreviousEpochs)
	c.TransferMarkers = maps.Clone(m.TransferMarkers)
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
