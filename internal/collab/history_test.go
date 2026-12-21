package collab

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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
	tm := wiki.NewTreeManager(configuration.CurrentConfig.MkDocs)
	s, err := NewSyncServer(tm, authn, stateDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	s.history.limits = HistoryLimits{CompactOperations: 150, CompactInterval: time.Hour, ArchiveRetention: 24 * time.Hour}
	d := tm.GetDocument(tm.IDOfRelPath("index.md"))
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
