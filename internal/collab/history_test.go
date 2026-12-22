package collab

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/auth"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/configuration"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki/wikitest"
	automerge "github.com/automerge/automerge-go"
)

// historyServer returns a sync server on a test wiki that compacts from 150 operations on, and
// the document index.md. Its workers do not run: the tests call compact themselves.
func historyServer(t *testing.T) (*SyncServer, *wiki.Document, string) {
	t.Helper()
	project := wikitest.New(t)
	stateDir := filepath.Join(project, ".state")
	authn, err := auth.Open(auth.Options{StateDir: stateDir, Server: configuration.CurrentConfig.Server})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = authn.Close() })
	tm := wiki.NewTreeManager(configuration.CurrentConfig.MkDocs, wikitest.Registry(t))
	tm.CreateItemTree()
	s, err := NewSyncServer(tm, authn, stateDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	s.history.limits = HistoryLimits{CompactOperations: 150, CompactInterval: time.Hour, ArchiveRetention: 24 * time.Hour}
	d := tm.DocumentAt("index.md")
	if d == nil {
		t.Fatal("no index.md")
	}
	return s, d, stateDir
}

// growDocument writes text with two actors and then adds operations without changing it
func growDocument(t *testing.T, s *SyncServer, d *wiki.Document, edits int) {
	t.Helper()
	err := s.withSession(d, func(ds *docSession) error {
		text := ds.doc.Path(ContentKey).Text()
		for i, actor := range []string{"aaaa", "bbbb"} {
			if err := ds.doc.SetActorID(actor); err != nil {
				return err
			}
			if err := text.Append(fmt.Sprintf("line %d\n", i)); err != nil {
				return err
			}
			if _, err := ds.doc.Commit("write"); err != nil {
				return err
			}
		}
		for range edits {
			if err := text.Insert(0, "x"); err != nil {
				return err
			}
			if _, err := ds.doc.Commit("x"); err != nil {
				return err
			}
			if err := text.Delete(0, 1); err != nil {
				return err
			}
			if _, err := ds.doc.Commit("y"); err != nil {
				return err
			}
		}
		ds.scheduleFlushLocked()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The operation count is saved with every state, matches a scan of it, and survives a restart;
// a compaction keeps the text and the authors and starts a smaller epoch
func TestCompactionKeepsTextAuthorsAndCountsOperations(t *testing.T) {
	s, d, stateDir := historyServer(t)
	growDocument(t, s, d, 200)
	meta, saved, err := s.store.Load("index.md")
	if err != nil {
		t.Fatal(err)
	}
	ops, err := countOperations(saved)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Operations != ops || ops < 150 {
		t.Fatalf("saved operations %d, the scan counts %d", meta.Operations, ops)
	}
	if got := s.store.MaxOperations(); got != ops {
		t.Errorf("MaxOperations %d, want %d", got, ops)
	}
	textBefore, _, err := s.ReadContent(d)
	if err != nil {
		t.Fatal(err)
	}
	authorsBefore, err := s.ReplayAuthorship(d)
	if err != nil {
		t.Fatal(err)
	}

	s.compact(meta.UUID)
	next, saved, err := s.store.Load("index.md")
	if err != nil {
		t.Fatal(err)
	}
	if next.Epoch == meta.Epoch || !slices.Equal(next.PreviousEpochs, []string{meta.Epoch}) || next.CompactedAt.IsZero() {
		t.Fatalf("not compacted: %+v", next)
	}
	if ops, err = countOperations(saved); err != nil || next.Operations != ops || ops >= 150 {
		t.Fatalf("operations of the new epoch %d, the scan counts %d (%v)", next.Operations, ops, err)
	}
	archive := s.store.ArchiveMetaOf(meta.UUID, meta.Epoch)
	if archive == nil || archive.ReplacedBy != next.Epoch || !archive.Transferred || archive.Operations != meta.Operations {
		t.Fatalf("archive %+v", archive)
	}
	textAfter, _, err := s.ReadContent(d)
	if err != nil || textAfter != textBefore {
		t.Fatalf("text %q, before %q (%v)", textAfter, textBefore, err)
	}
	authorsAfter, err := s.ReplayAuthorship(d)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := fmt.Sprint(authorsAfter.Runs), fmt.Sprint(authorsBefore.Runs); got != want {
		t.Errorf("authors %s, before %s", got, want)
	}

	// persisted
	store, err := NewStateStore(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if got := store.Meta("index.md"); got == nil || got.Operations != next.Operations || got.Epoch != next.Epoch {
		t.Fatalf("after a restart: %+v", got)
	}

	// not again within the interval
	growDocument(t, s, d, 200)
	epoch := s.store.Meta("index.md").Epoch
	s.compact(meta.UUID)
	if s.store.Meta("index.md").Epoch != epoch {
		t.Error("compacted again within the interval")
	}
}

// A page opened or saved while a compaction builds the new epoch keeps its epoch: the
// compaction aborts and drops its archive
func TestCompactionAbortsWhenThePageChangesMeanwhile(t *testing.T) {
	for name, during := range map[string]func(s *SyncServer, d *wiki.Document) error{
		"opened": func(s *SyncServer, d *wiki.Document) error {
			s.mu.Lock()
			defer s.mu.Unlock()
			session, err := s.loadSession("index.md", d.Path, d.ID)
			if err == nil {
				s.sessions["index.md"] = session
			}
			return err
		},
		"saved": func(s *SyncServer, d *wiki.Document) error {
			return s.withSession(d, func(ds *docSession) error {
				if err := ds.doc.Path(ContentKey).Text().Append("more\n"); err != nil {
					return err
				}
				if _, err := ds.doc.Commit("more"); err != nil {
					return err
				}
				ds.scheduleFlushLocked()
				return nil
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, d, _ := historyServer(t)
			growDocument(t, s, d, 200)
			meta := s.store.Meta("index.md")
			compactionHook = func(stage string, uuid string) {
				if err := during(s, d); err != nil {
					t.Error(err)
				}
			}
			t.Cleanup(func() { compactionHook = nil })
			s.compact(meta.UUID)
			if got := s.store.Meta("index.md"); got.Epoch != meta.Epoch || len(got.PreviousEpochs) != 0 {
				t.Fatalf("compacted although the page changed: %+v", got)
			}
			if s.store.ArchiveMetaOf(meta.UUID, meta.Epoch) != nil {
				t.Error("the archive of the aborted compaction is still there")
			}
		})
	}
}

// A stop in the middle of the commit: with the new meta written, the start finishes the
// compaction; with only the new state, it drops it and its archive
func TestCompactionCrashRecovery(t *testing.T) {
	stateOf := func(text string) []byte {
		doc := automerge.New()
		if err := doc.Path(ContentKey).Set(automerge.NewText(text)); err != nil {
			t.Fatal(err)
		}
		if _, err := doc.Commit("import"); err != nil {
			t.Fatal(err)
		}
		return doc.Save()
	}
	oldState, newState := stateOf("old"), stateOf("new")
	for name, tc := range map[string]struct {
		files     func(store *StateStore, newMeta []byte) error
		committed bool
	}{
		"both next files": {committed: true, files: func(store *StateStore, newMeta []byte) error {
			if err := os.WriteFile(store.docFile(store.activeDir(), "u")+stateNextSuffix, newState, 0o644); err != nil {
				return err
			}
			return os.WriteFile(store.metaFile(store.activeDir(), "u")+stateNextSuffix, newMeta, 0o644)
		}},
		"state renamed": {committed: true, files: func(store *StateStore, newMeta []byte) error {
			if err := os.WriteFile(store.docFile(store.activeDir(), "u"), newState, 0o644); err != nil {
				return err
			}
			return os.WriteFile(store.metaFile(store.activeDir(), "u")+stateNextSuffix, newMeta, 0o644)
		}},
		"only the state": {committed: false, files: func(store *StateStore, _ []byte) error {
			return os.WriteFile(store.docFile(store.activeDir(), "u")+stateNextSuffix, newState, 0o644)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			store, err := NewStateStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			meta := &DocumentMeta{UUID: "u", Path: "page.md", Epoch: "a"}
			if err = store.Save(meta, oldState); err != nil {
				t.Fatal(err)
			}
			if err = store.WriteArchive(&ArchiveMeta{UUID: "u", Path: "page.md", Epoch: "a", ReplacedBy: "b", Transferred: true}, oldState); err != nil {
				t.Fatal(err)
			}
			next := copyMeta(meta)
			next.Epoch, next.PreviousEpochs = "b", []string{"a"}
			data, err := json.Marshal(next)
			if err != nil {
				t.Fatal(err)
			}
			if err = tc.files(store, data); err != nil {
				t.Fatal(err)
			}

			store, err = NewStateStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			got, state, err := store.Load("page.md")
			if err != nil {
				t.Fatal(err)
			}
			wantEpoch, wantState := "a", oldState
			if tc.committed {
				wantEpoch, wantState = "b", newState
			}
			if got.Epoch != wantEpoch || string(state) != string(wantState) {
				t.Fatalf("epoch %s, want %s (state matches: %v)", got.Epoch, wantEpoch, string(state) == string(wantState))
			}
			if archived := store.ArchiveMetaOf("u", "a") != nil; archived != tc.committed {
				t.Errorf("archive kept: %v, want %v", archived, tc.committed)
			}
			entries, err := os.ReadDir(store.activeDir())
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				if filepath.Ext(e.Name()) == stateNextSuffix {
					t.Errorf("%s left over", e.Name())
				}
			}
		})
	}
}

// A transfer carries every change over exactly once: after a stop between saving the archive
// and saving the current document, and when it runs again
func TestArchiveTransferIsIdempotent(t *testing.T) {
	s, d, _ := historyServer(t)
	growDocument(t, s, d, 200)
	meta := s.store.Meta("index.md")
	s.compact(meta.UUID)
	before, _, err := s.ReadContent(d)
	if err != nil {
		t.Fatal(err)
	}

	// a client's change against the archived epoch
	archive, state, err := s.store.LoadArchive(meta.UUID, meta.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	client, err := automerge.Load(state)
	if err != nil {
		t.Fatal(err)
	}
	archiveHeads := client.Heads()
	if err = client.SetActorID("cccc"); err != nil {
		t.Fatal(err)
	}
	if err = client.Path(ContentKey).Text().Insert(0, "offline\n"); err != nil {
		t.Fatal(err)
	}
	if _, err = client.Commit("offline"); err != nil {
		t.Fatal(err)
	}
	changes, err := client.Changes(archiveHeads...)
	if err != nil {
		t.Fatal(err)
	}

	// the archive has it, the current document not: a stop between the two saves
	archive.Heads, archive.Transferred = formatHeads(client.Heads()), false
	if err = s.store.SaveArchive(archive, client.Save()); err != nil {
		t.Fatal(err)
	}
	want := "offline\n" + before
	for i := range 2 {
		if err = s.transferStored(meta.UUID, meta.Epoch); err != nil {
			t.Fatal(err)
		}
		if text, _, err := s.ReadContent(d); err != nil || text != want {
			t.Fatalf("run %d: %q (%v)", i, text, err)
		}
	}
	if got := s.store.ArchiveMetaOf(meta.UUID, meta.Epoch); !got.Transferred {
		t.Error("archive not transferred")
	}

	// the same changes uploaded again
	archive, state, err = s.store.LoadArchive(meta.UUID, meta.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := automerge.Load(state)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.transferArchive(meta.UUID, archive, doc, changes); err != nil {
		t.Fatal(err)
	}
	if text, _, err := s.ReadContent(d); err != nil || text != want {
		t.Fatalf("after uploading again: %q (%v)", text, err)
	}
	if got := s.store.Meta("index.md").TransferMarkers[meta.Epoch]; got == "" {
		t.Error("no cached transfer marker")
	}
}

// Archive names hold only letters, digits, - and _: the epoch can come from a client
func TestArchiveNames(t *testing.T) {
	store, err := NewStateStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][2]string{{"u", ""}, {"", "e"}, {"u", "../x"}, {"u", "a.b"}, {"u/x", "e"}, {"u", `a\b`}, {"u", "*"}, {"u", string(make([]byte, 65))}} {
		if _, err := store.archiveName(bad[0], bad[1]); err == nil {
			t.Errorf("archiveName(%q, %q) accepted", bad[0], bad[1])
		}
		if store.ArchiveMetaOf(bad[0], bad[1]) != nil {
			t.Errorf("ArchiveMetaOf(%q, %q) found something", bad[0], bad[1])
		}
	}
	if _, err := store.archiveName("0123abcd-ef", "Epoch_1"); err != nil {
		t.Error(err)
	}
}

// LoadChange refuses bytes that are no change, and the upload scan refuses more changes than
// its limit, summed over calls
func TestUploadedChangesAreChecked(t *testing.T) {
	for _, garbage := range [][]byte{nil, []byte("garbage"), {0x85, 0x6f, 0x4a, 0x83, 1, 2, 3, 4, 1, 0}} {
		if _, err := automerge.LoadChange(garbage); err == nil {
			t.Errorf("LoadChange(%x) accepted", garbage)
		}
	}
	doc := automerge.New()
	for i := range 3 {
		if err := doc.Path(ContentKey).Set(fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
		if _, err := doc.Commit("c"); err != nil {
			t.Fatal(err)
		}
	}
	changes, err := doc.Changes()
	if err != nil {
		t.Fatal(err)
	}
	lim := syncMessageLimits()
	lim.changes = 2
	scan := &docScan{lim: lim}
	chunks, err := scanChangeChunks(automerge.SaveChanges(changes[:2]), scan)
	if err != nil || len(chunks) != 2 {
		t.Fatalf("%d chunks (%v)", len(chunks), err)
	}
	for i, chunk := range chunks {
		ch, err := automerge.LoadChange(chunk)
		if err != nil || ch.Hash() != changes[i].Hash() {
			t.Fatalf("chunk %d: %v", i, err)
		}
	}
	if _, err = scanChangeChunks(changes[2].Save(), scan); !isScanLimit(err) {
		t.Errorf("the third change: %v, want a limit", err)
	}
	if _, err = scanChangeChunks([]byte("garbage that is long"), &docScan{lim: syncMessageLimits()}); err == nil {
		t.Error("garbage accepted")
	}
}

// When the rename of the new state fails, nothing of the compaction stays; when the rename of
// the new meta fails, the meta is written in place and the index follows the new epoch
func TestCompactionCommitFailures(t *testing.T) {
	failRename := func(t *testing.T, suffix string) {
		renameFile = func(from string, to string) error {
			if strings.HasSuffix(from, suffix) {
				return errors.New("rename fails")
			}
			return os.Rename(from, to)
		}
		t.Cleanup(func() { renameFile = os.Rename })
	}
	t.Run("state", func(t *testing.T) {
		s, d, stateDir := historyServer(t)
		growDocument(t, s, d, 200)
		meta := s.store.Meta("index.md")
		failRename(t, stateDocSuffix+stateNextSuffix)
		s.compact(meta.UUID)
		if got := s.store.Meta("index.md"); got.Epoch != meta.Epoch {
			t.Fatalf("epoch %s, want %s", got.Epoch, meta.Epoch)
		}
		if s.store.ArchiveMetaOf(meta.UUID, meta.Epoch) != nil {
			t.Error("archive kept")
		}
		assertNoNextFiles(t, filepath.Join(stateDir, stateDocumentsDir))
		store, err := NewStateStore(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		if got := store.Meta("index.md"); got.Epoch != meta.Epoch {
			t.Fatalf("after a restart: epoch %s, want %s", got.Epoch, meta.Epoch)
		}
	})
	t.Run("meta", func(t *testing.T) {
		s, d, stateDir := historyServer(t)
		growDocument(t, s, d, 200)
		meta := s.store.Meta("index.md")
		generation := s.store.Generation(meta.UUID)
		failRename(t, stateMetaSuffix+stateNextSuffix)
		s.compact(meta.UUID)
		next := s.store.Meta("index.md")
		if next.Epoch == meta.Epoch || s.store.Generation(meta.UUID) == generation {
			t.Fatalf("index not at the new epoch: %+v", next)
		}
		if s.store.ArchiveMetaOf(meta.UUID, meta.Epoch) == nil {
			t.Error("archive dropped")
		}
		assertNoNextFiles(t, filepath.Join(stateDir, stateDocumentsDir))
		text, _, err := s.ReadContent(d)
		if err != nil || text != "# Home\nline 0\nline 1\n" {
			t.Fatalf("text %q (%v)", text, err)
		}
		store, err := NewStateStore(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		if got := store.Meta("index.md"); got.Epoch != next.Epoch {
			t.Fatalf("after a restart: epoch %s, want %s", got.Epoch, next.Epoch)
		}
	})
}

// When the meta can neither be renamed nor written in place, the compaction still counts:
// the index follows the new state, and the next start puts the new meta in place
func TestCompactionCommitWithoutMeta(t *testing.T) {
	s, d, stateDir := historyServer(t)
	growDocument(t, s, d, 200)
	meta := s.store.Meta("index.md")
	renameFile = func(from string, to string) error {
		if strings.HasSuffix(from, stateMetaSuffix+stateNextSuffix) {
			return errors.New("rename fails")
		}
		return os.Rename(from, to)
	}
	writeFileDurable = func(string, io.Reader) error { return errors.New("write fails") }
	t.Cleanup(func() { renameFile, writeFileDurable = os.Rename, wiki.WriteFileDurable })
	s.compact(meta.UUID)
	next := s.store.Meta("index.md")
	if next.Epoch == meta.Epoch || s.store.ArchiveMetaOf(meta.UUID, meta.Epoch) == nil {
		t.Fatalf("not committed: %+v", next)
	}
	if _, err := os.Stat(filepath.Join(stateDir, stateDocumentsDir, meta.UUID+stateMetaSuffix+stateNextSuffix)); err != nil {
		t.Fatalf("the new meta waits in its .next file: %v", err)
	}
	renameFile, writeFileDurable = os.Rename, wiki.WriteFileDurable

	store, err := NewStateStore(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	got, state, err := store.Load("index.md")
	if err != nil || got.Epoch != next.Epoch {
		t.Fatalf("after a restart: %+v (%v)", got, err)
	}
	doc, err := automerge.Load(state)
	if err != nil {
		t.Fatal(err)
	}
	if text, err := TextAt(doc, mustParseHeads(t, got.DiskBaseHeads)); err != nil || text != "# Home\nline 0\nline 1\n" {
		t.Fatalf("text at the disk base %q (%v)", text, err)
	}
	assertNoNextFiles(t, filepath.Join(stateDir, stateDocumentsDir))
}

func mustParseHeads(t *testing.T, hexHeads []string) []automerge.ChangeHash {
	t.Helper()
	heads, err := parseHeads(hexHeads)
	if err != nil {
		t.Fatal(err)
	}
	return heads
}

// A leftover new meta of a compaction goes with the next write of the meta, and with a delete,
// a discard or a corrupt state, so a restart cannot bring it back
func TestLeftoverCompactionMetaIsRemoved(t *testing.T) {
	for name, act := range map[string]func(store *StateStore, meta *DocumentMeta) error{
		"save":      func(store *StateStore, meta *DocumentMeta) error { return store.Save(meta, []byte("state")) },
		"save meta": func(store *StateStore, meta *DocumentMeta) error { return store.SaveMeta(meta) },
		"archive":   func(store *StateStore, meta *DocumentMeta) error { return store.Archive(meta.Path) },
		"discard":   func(store *StateStore, meta *DocumentMeta) error { return store.Discard(meta) },
		"corrupt":   func(store *StateStore, meta *DocumentMeta) error { return store.MarkCorrupt(meta) },
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			store, err := NewStateStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			meta := &DocumentMeta{UUID: "u", Path: "page.md", Epoch: "a"}
			if err = store.Save(meta, []byte("state")); err != nil {
				t.Fatal(err)
			}
			leftover := store.metaFile(store.activeDir(), "u") + stateNextSuffix
			if err = os.WriteFile(leftover, []byte(`{"uuid":"u","path":"page.md","epoch":"old"}`), 0o644); err != nil {
				t.Fatal(err)
			}
			if err = act(store, meta); err != nil {
				t.Fatal(err)
			}
			if _, err = os.Stat(leftover); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("leftover meta still there: %v", err)
			}
			store, err = NewStateStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			if got := store.Meta("page.md"); got != nil && got.Epoch != "a" {
				t.Fatalf("after a restart: %+v", got)
			}
		})
	}
}

func assertNoNextFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), stateNextSuffix) {
			t.Errorf("%s left over", e.Name())
		}
	}
}

// archivedClientChange returns a change of the actor against the archived epoch
func archivedClientChange(t *testing.T, s *SyncServer, meta *DocumentMeta, actor string, text string) (*ArchiveMeta, *automerge.Doc, []*automerge.Change) {
	t.Helper()
	archive, state, err := s.store.LoadArchive(meta.UUID, meta.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := automerge.Load(state)
	if err != nil {
		t.Fatal(err)
	}
	client, err := doc.Fork()
	if err != nil {
		t.Fatal(err)
	}
	if err = client.SetActorID(actor); err != nil {
		t.Fatal(err)
	}
	if err = client.Path(ContentKey).Text().Insert(0, text); err != nil {
		t.Fatal(err)
	}
	if _, err = client.Commit("offline"); err != nil {
		t.Fatal(err)
	}
	changes, err := client.Changes(doc.Heads()...)
	if err != nil {
		t.Fatal(err)
	}
	return archive, doc, changes
}

// A change with the message of a transfer marker by anyone but the server is no marker
func TestForgedTransferMarkerIsIgnored(t *testing.T) {
	s, d, _ := historyServer(t)
	growDocument(t, s, d, 200)
	meta := s.store.Meta("index.md")
	s.compact(meta.UUID)
	err := s.withSession(d, func(ds *docSession) error {
		if err := ds.doc.SetActorID("dddd"); err != nil {
			return err
		}
		head := ds.doc.Heads()[0]
		if _, err := ds.doc.Commit(markerMessage(meta.Epoch, []automerge.ChangeHash{head}), automerge.CommitOptions{AllowEmpty: true}); err != nil {
			return err
		}
		ds.scheduleFlushLocked()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	archive, doc, changes := archivedClientChange(t, s, meta, "cccc", "offline\n")
	if _, err = s.transferArchive(meta.UUID, archive, doc, changes); err != nil {
		t.Fatal(err)
	}
	if text, _, err := s.ReadContent(d); err != nil || text != "offline\n# Home\nline 0\nline 1\n" {
		t.Fatalf("text %q (%v)", text, err)
	}
}

// renameStub records the rename records copied to a fresh actor
type renameStub struct{ copied [][3]string }

func (r *renameStub) IsReserved(string) bool               { return false }
func (r *renameStub) Blocks(string) bool                   { return false }
func (r *renameStub) ReservedBelow(string) []string        { return nil }
func (r *renameStub) Move(string, string)                  {}
func (r *renameStub) RenameRecords(string) []RenameRecord  { return nil }
func (r *renameStub) StoreRenames([]RenameRecord) error    { return nil }
func (r *renameStub) RenamedFrom(string, string) bool      { return false }
func (r *renameStub) HasRenameActor(string, []string) bool { return false }
func (r *renameStub) RenamePages() []string                { return nil }
func (r *renameStub) HasRenameRecords(string) bool         { return false }
func (r *renameStub) ItemID(string) string                 { return "" }
func (r *renameStub) PageMoved(string, []string)           {}
func (r *renameStub) CopyRenameActor(page, from, to string) {
	r.copied = append(r.copied, [3]string{page, from, to})
}

// An actor that already wrote in the current epoch after the marker transfers with a fresh
// actor of the same account and app token, and its rename records follow it
func TestTransferUsesFreshActorWhenTheActorWroteMeanwhile(t *testing.T) {
	s, d, _ := historyServer(t)
	stub := &renameStub{}
	s.SetReservations(stub)
	actor := "cccc"
	if err := s.actors.store.StoreActorBinding(actor, auth.ActorBinding{Subject: "acc", AppTokenID: "tok", AppTokenName: "Claude"}); err != nil {
		t.Fatal(err)
	}
	s.actors.actors[actor] = auth.ActorBinding{Subject: "acc", AppTokenID: "tok", AppTokenName: "Claude"}
	growDocument(t, s, d, 200)
	meta := s.store.Meta("index.md")
	s.compact(meta.UUID)
	err := s.withSession(d, func(ds *docSession) error {
		if err := ds.doc.SetActorID(actor); err != nil {
			return err
		}
		if err := ds.doc.Path(ContentKey).Text().Append("live\n"); err != nil {
			return err
		}
		if _, err := ds.doc.Commit("live"); err != nil {
			return err
		}
		ds.scheduleFlushLocked()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	archive, doc, changes := archivedClientChange(t, s, meta, actor, "offline\n")
	if _, err = s.transferArchive(meta.UUID, archive, doc, changes); err != nil {
		t.Fatal(err)
	}
	if text, _, err := s.ReadContent(d); err != nil || text != "offline\n# Home\nline 0\nline 1\nlive\n" {
		t.Fatalf("text %q (%v)", text, err)
	}
	if len(stub.copied) != 1 || stub.copied[0][0] != meta.UUID || stub.copied[0][1] != actor {
		t.Fatalf("copied rename records %v", stub.copied)
	}
	fresh := stub.copied[0][2]
	if b, ok := s.actors.Binding(fresh); !ok || b.Subject != "acc" || b.AppTokenID != "tok" || b.AppTokenName != "Claude" {
		t.Fatalf("fresh actor %s bound to %+v", fresh, b)
	}
	err = s.withSession(d, func(ds *docSession) error {
		all, err := ds.doc.Changes()
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(all, func(ch *automerge.Change) bool { return ch.ActorID() == fresh }) {
			t.Error("no change of the fresh actor")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
