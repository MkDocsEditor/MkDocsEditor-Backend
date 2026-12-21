package collab

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
)

// The archive of the state store: the epochs that compactions replaced, kept for a while so the
// offline changes of clients of such an epoch still merge precisely. See docs/sync-protocol.md
// "History size and compaction".
//
//	<dir>/documents/archive/<uuid>.<epoch>.automerge   the old state as it was saved
//	<dir>/documents/archive/<uuid>.<epoch>.json        ArchiveMeta

// ErrStateChanged is returned by CommitCompaction when the state of the document was written
// since the compaction read it
var ErrStateChanged = errors.New("the document state changed during the compaction")

// errCommitIncomplete is a compaction whose new state is in place but whose meta is not: the
// next start finishes it, so its archive must stay
var errCommitIncomplete = errors.New("the compaction is committed, the next start finishes it")

// ArchiveMeta is the sidecar of an archived epoch
type ArchiveMeta struct {
	UUID string `json:"uuid"`
	// Path of the document at the compaction, for people looking at the folder
	Path string `json:"path"`
	// Epoch is the archived epoch, ReplacedBy the epoch the compaction started
	Epoch      string    `json:"epoch"`
	ReplacedBy string    `json:"replacedBy"`
	ArchivedAt time.Time `json:"archivedAt"`
	// CompactedHeads are the heads at the compaction, Heads those at the last save
	CompactedHeads []string `json:"compactedHeads"`
	Heads          []string `json:"heads"`
	// Transferred is true when the changes up to Heads are in the epoch that replaced this one
	Transferred bool  `json:"transferred"`
	Operations  int64 `json:"operations,omitempty"`
	// TransferMarkers caches the last transfer marker of each older epoch carried over into this
	// one (a page compacted twice)
	TransferMarkers map[string]string `json:"transferMarkers,omitempty"`
	// Failures counts the failed transfers in a row, LastFailure is the time of the last one
	Failures    int       `json:"failures,omitempty"`
	LastFailure time.Time `json:"lastFailure,omitzero"`
}

func (s *StateStore) archiveDir() string {
	return filepath.Join(s.dir, stateDocumentsDir, stateArchiveDir)
}

// archivePart is what a uuid or an epoch in the name of an archive may hold
var archivePart = regexp.MustCompile(`^[0-9A-Za-z_-]{1,64}$`)

// archiveName is the name of the files of an archived epoch without suffix. Epochs and uuids
// are hex or canonical UUIDs, never path separators; anything else is refused (the epoch may
// come from a client's hello).
func (s *StateStore) archiveName(uuid string, epoch string) (string, error) {
	if !archivePart.MatchString(uuid) || !archivePart.MatchString(epoch) {
		return "", fmt.Errorf("invalid archive name %q.%q", uuid, epoch)
	}
	return filepath.Join(s.archiveDir(), uuid+"."+epoch), nil
}

// WriteArchive writes an archived epoch, synced to disk with its folder, so the commit of the
// compaction never refers to an archive that a crash lost
func (s *StateStore) WriteArchive(meta *ArchiveMeta, state []byte) error {
	name, err := s.archiveName(meta.UUID, meta.Epoch)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	s.lock.Lock()
	defer s.lock.Unlock()
	if err = wiki.WriteFileDurable(name+stateDocSuffix, bytes.NewReader(state)); err != nil {
		return err
	}
	if err = wiki.WriteFileDurable(name+stateMetaSuffix, bytes.NewReader(data)); err != nil {
		return err
	}
	return syncDir(s.archiveDir())
}

// SaveArchive writes the meta of an archived epoch, and before it its state if state is not
// nil, so the meta never claims heads the state on disk does not have
func (s *StateStore) SaveArchive(meta *ArchiveMeta, state []byte) error {
	name, err := s.archiveName(meta.UUID, meta.Epoch)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	s.lock.Lock()
	defer s.lock.Unlock()
	if state != nil {
		if err = wiki.WriteFileDurable(name+stateDocSuffix, bytes.NewReader(state)); err != nil {
			return err
		}
	}
	return wiki.WriteFileDurable(name+stateMetaSuffix, bytes.NewReader(data))
}

// ArchiveMetaOf returns the meta of an archived epoch, nil if there is none
func (s *StateStore) ArchiveMetaOf(uuid string, epoch string) *ArchiveMeta {
	name, err := s.archiveName(uuid, epoch)
	if err != nil {
		return nil
	}
	s.lock.Lock()
	defer s.lock.Unlock()
	meta, err := readArchiveMeta(name + stateMetaSuffix)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Printf("Unable to read the archive %s/%s: %v", uuid, epoch, err)
		}
		return nil
	}
	return meta
}

// LoadArchive returns the meta and the state of an archived epoch
func (s *StateStore) LoadArchive(uuid string, epoch string) (*ArchiveMeta, []byte, error) {
	name, err := s.archiveName(uuid, epoch)
	if err != nil {
		return nil, nil, err
	}
	s.lock.Lock()
	defer s.lock.Unlock()
	meta, err := readArchiveMeta(name + stateMetaSuffix)
	if err != nil {
		return nil, nil, err
	}
	state, err := os.ReadFile(name + stateDocSuffix)
	if err != nil {
		return nil, nil, err
	}
	return meta, state, nil
}

// DeleteArchive removes an archived epoch
func (s *StateStore) DeleteArchive(uuid string, epoch string) error {
	name, err := s.archiveName(uuid, epoch)
	if err != nil {
		return err
	}
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.deleteArchiveLocked(name)
}

func (s *StateStore) deleteArchiveLocked(name string) error {
	// the state goes first: a meta without state is no archive
	for _, suffix := range []string{stateDocSuffix, stateMetaSuffix} {
		if err := os.Remove(name + suffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// ArchiveInfo is an archived epoch with the size of its state
type ArchiveInfo struct {
	Meta  *ArchiveMeta
	Bytes int64
}

// Archives lists the archived epochs
func (s *StateStore) Archives() ([]ArchiveInfo, error) {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.archivesLocked()
}

func (s *StateStore) archivesLocked() ([]ArchiveInfo, error) {
	entries, err := os.ReadDir(s.archiveDir())
	if err != nil {
		return nil, err
	}
	var out []ArchiveInfo
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), stateMetaSuffix) {
			continue
		}
		path := filepath.Join(s.archiveDir(), e.Name())
		meta, err := readArchiveMeta(path)
		if err != nil {
			log.Printf("Ignoring the archive sidecar %s: %v", e.Name(), err)
			continue
		}
		info, err := os.Stat(strings.TrimSuffix(path, stateMetaSuffix) + stateDocSuffix)
		if err != nil {
			log.Printf("Ignoring the archive %s without its state: %v", e.Name(), err)
			continue
		}
		out = append(out, ArchiveInfo{Meta: meta, Bytes: info.Size()})
	}
	slices.SortFunc(out, func(a, b ArchiveInfo) int { return a.Meta.ArchivedAt.Compare(b.Meta.ArchivedAt) })
	return out, nil
}

func readArchiveMeta(path string) (*ArchiveMeta, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var meta ArchiveMeta
	if err = json.Unmarshal(data, &meta); err != nil {
		return nil, err
	}
	if meta.UUID == "" || meta.Epoch == "" {
		return nil, errors.New("no uuid or epoch")
	}
	return &meta, nil
}

// CommitCompaction makes a new epoch the state of a document, if the state of its uuid was not
// written since generation: the new state and meta go to .next files, which are then renamed
// over the old ones (recoverCompactions finishes or drops this after a crash). The archive must
// be on disk already. authorship is the snapshot of the new epoch, nil for none.
func (s *StateStore) CommitCompaction(meta *DocumentMeta, state []byte, generation uint64, authorship []byte) error {
	s.lock.Lock()
	defer s.lock.Unlock()
	current, ok := s.index[meta.Path]
	if !ok || current.UUID != meta.UUID || s.generations[meta.UUID] != generation {
		return ErrStateChanged
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	doc, metaFile := s.docFile(s.activeDir(), meta.UUID), s.metaFile(s.activeDir(), meta.UUID)
	if err = wiki.WriteFileDurable(doc+stateNextSuffix, bytes.NewReader(state)); err != nil {
		return err
	}
	if err = wiki.WriteFileDurable(metaFile+stateNextSuffix, bytes.NewReader(data)); err != nil {
		if rerr := os.Remove(doc + stateNextSuffix); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			log.Printf("Unable to remove the new state of the compaction of %s: %v", meta.Path, rerr)
		}
		return err
	}
	// from here on the new epoch is committed: a crash is finished by recoverCompactions
	if err = renameFile(doc+stateNextSuffix, doc); err != nil {
		// nothing committed: the next start must not finish it over later edits. The meta is
		// the commit marker, so it goes first: if removing the state fails, the next start
		// drops the state alone
		for _, f := range []string{metaFile + stateNextSuffix, doc + stateNextSuffix} {
			if rerr := os.Remove(f); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
				log.Printf("Unable to remove %s of the compaction of %s that did not commit: %v", f, meta.Path, rerr)
			}
		}
		return err
	}
	var incomplete error
	if err = renameFile(metaFile+stateNextSuffix, metaFile); err != nil {
		// the new state is in place, so its meta must be too: the index follows it either
		// way, and the next write of the meta removes the .next file (writeMeta)
		if werr := writeFileDurable(metaFile, bytes.NewReader(data)); werr != nil {
			incomplete = fmt.Errorf("%w: %v; %v", errCommitIncomplete, err, werr)
		} else if rerr := os.Remove(metaFile + stateNextSuffix); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			log.Printf("Unable to remove the new meta of the compaction of %s: %v", meta.Path, rerr)
		}
	}
	if err = syncDir(s.activeDir()); err != nil {
		log.Printf("Unable to sync the state folder after the compaction of %s: %v", meta.Path, err)
	}
	s.bumpLocked(meta.UUID)
	s.index[meta.Path] = copyMeta(meta)
	if authorship != nil {
		if err = wiki.WriteFile(s.authorshipFile(s.activeDir(), meta.UUID), authorship); err != nil {
			log.Printf("Unable to write the authorship snapshot of the new epoch of %s: %v", meta.Path, err)
		}
	} else if err = os.Remove(s.authorshipFile(s.activeDir(), meta.UUID)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("Unable to remove the authorship snapshot of the old epoch of %s: %v", meta.Path, err)
	}
	return incomplete
}

// renameFile and writeFileDurable are replaced by tests to make a step of the commit fail
var (
	renameFile       = os.Rename
	writeFileDurable = wiki.WriteFileDurable
)

// recoverCompactions finishes the compactions whose new state was complete when the server
// stopped (a .json.next exists), and drops those that had not committed (only a .automerge.next)
func (s *StateStore) recoverCompactions() error {
	dir := s.activeDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, stateNextSuffix) {
			continue
		}
		base := strings.TrimSuffix(name, stateNextSuffix)
		switch {
		case strings.HasSuffix(base, stateMetaSuffix):
			uuid := strings.TrimSuffix(base, stateMetaSuffix)
			doc := s.docFile(dir, uuid)
			if err = os.Rename(doc+stateNextSuffix, doc); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			if err = os.Rename(filepath.Join(dir, name), filepath.Join(dir, base)); err != nil {
				return err
			}
			log.Printf("Finished the compaction of the state %s that a stop cut off", uuid)
		case strings.HasSuffix(base, stateDocSuffix):
			uuid := strings.TrimSuffix(base, stateDocSuffix)
			if _, err := os.Stat(s.metaFile(dir, uuid) + stateNextSuffix); err == nil {
				// handled with its meta
				continue
			}
			if err = os.Remove(filepath.Join(dir, name)); err != nil {
				return err
			}
			log.Printf("Dropped the compaction of the state %s that had not committed", uuid)
		}
	}
	return nil
}

// cleanupArchives deletes the archives whose epoch is still the epoch of their uuid's state:
// written by a compaction that did not commit. Runs after the index was built.
func (s *StateStore) cleanupArchives() error {
	archives, err := s.archivesLocked()
	if err != nil {
		return err
	}
	// every state, active and deleted
	metas := make([]*DocumentMeta, 0, len(s.index)+len(s.deleted))
	for _, meta := range s.index {
		metas = append(metas, meta)
	}
	for _, states := range s.deleted {
		metas = append(metas, states...)
	}
	for _, a := range archives {
		for _, meta := range metas {
			if meta.UUID == a.Meta.UUID && meta.Epoch == a.Meta.Epoch {
				name, err := s.archiveName(a.Meta.UUID, a.Meta.Epoch)
				if err != nil {
					return err
				}
				if err = s.deleteArchiveLocked(name); err != nil {
					return err
				}
				log.Printf("Deleted the archive of the epoch %s of %s: its compaction had not committed", a.Meta.Epoch, meta.Path)
				break
			}
		}
	}
	return nil
}

// syncDir syncs a folder, so the files renamed into it survive a crash
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}
