package collab

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/auth"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/references"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
	automerge "github.com/automerge/automerge-go"
)

// Reasons of rejected moves (details.reason), see docs/references.md section 11
const (
	MoveReasonInvalidName = "invalid-name"
	MoveReasonBlacklisted = "blacklisted"
	MoveReasonIntoItself  = "into-itself"
	MoveReasonRoot        = "root"
	MoveReasonNoChange    = "no-change"
	MoveReasonInvalidType = "invalid-type"
	MoveReasonExists      = "exists"
)

type (
	// MoveRequest is the body of POST /move/
	MoveRequest struct {
		Type             string `json:"type"`
		ID               string `json:"id"`
		Parent           string `json:"parent"`
		Name             string `json:"name"`
		DryRun           bool   `json:"dryRun"`
		UpdateReferences *bool  `json:"updateReferences"`
	}

	// MovedItem is an item whose path changes. Its id stays: OldID and NewID are both ID and
	// go in B5 of docs/stable-ids.md, once no client reads them.
	MovedItem struct {
		Type    string `json:"type"`
		ID      string `json:"id"`
		OldID   string `json:"oldId"`
		NewID   string `json:"newId"`
		OldPath string `json:"oldPath"`
		NewPath string `json:"newPath"`
	}

	// DocumentChange lists the changed lines of a document. NewDocumentID is the DocumentID.
	DocumentChange struct {
		DocumentID    string                `json:"documentId"`
		NewDocumentID string                `json:"newDocumentId"`
		Path          string                `json:"path"`
		NewPath       string                `json:"newPath"`
		Edits         []references.LineEdit `json:"edits"`
	}

	// MoveResult is the answer of POST /move/, for the preview and the move
	MoveResult struct {
		DryRun bool   `json:"dryRun"`
		Type   string `json:"type"`
		// ID is the id of the moved item, which stays; OldID and NewID are both ID and go in B5
		ID        string                  `json:"id"`
		OldID     string                  `json:"oldId"`
		NewID     string                  `json:"newId"`
		OldPath   string                  `json:"oldPath"`
		NewPath   string                  `json:"newPath"`
		Item      any                     `json:"item,omitempty"`
		Moved     []MovedItem             `json:"moved"`
		Documents []DocumentChange        `json:"documents"`
		Config    []references.ConfigEdit `json:"config"`
		Commit    string                  `json:"commit,omitempty"`
	}
)

// MoveErrorKind says why a move was rejected
type MoveErrorKind int

const (
	// MoveInvalid is a move that makes no sense
	MoveInvalid MoveErrorKind = iota
	// MoveNotFound is a move of an item or into a section that does not exist
	MoveNotFound
	// MoveConflict is a move onto an existing item
	MoveConflict
)

// MoveError is a rejected move
type MoveError struct {
	Kind    MoveErrorKind
	Message string
	Details map[string]any
}

func (e *MoveError) Error() string {
	return e.Message
}

func badMove(reason string, message string) *MoveError {
	return &MoveError{Kind: MoveInvalid, Message: message, Details: map[string]any{"reason": reason}}
}

// CompletedMove tells what a move did, for whoever commits and audits it
type CompletedMove struct {
	ItemType string
	OldRel   string
	NewRel   string
	// Rename is true if the item stayed in its section
	Rename bool
	User   *auth.User
	// ChangedPaths are the documents whose references were rewritten, with their new paths
	ChangedPaths []string
}

// moveOp is a validated move
type moveOp struct {
	itemType string
	oldID    string
	oldRel   string
	newRel   string
	oldAbs   string
	newAbs   string
	rename   bool
	user     *auth.User
	dryRun   bool
	refs     bool
}

func (op *moveOp) mapPath(p string) string {
	if m, ok := wiki.MovePath(p, op.oldRel, op.newRel); ok {
		return m
	}
	return p
}

// Move validates and runs a move, see docs/references.md section 5. A move that is not a dry run
// returns what it did, so the caller can commit and audit it.
func (s *SyncServer) Move(req *MoveRequest, user *auth.User) (*MoveResult, *CompletedMove, error) {
	tm := s.treeManager

	// lock order as everywhere: the sync server, then the docs folder
	s.mu.Lock()
	locked := true
	unlock := func() {
		if locked {
			tm.UnlockFS()
			s.mu.Unlock()
			locked = false
		}
	}
	tm.LockFS()
	defer unlock()

	lookup := references.NewTreeLookup(tm.Root())
	// links to files on their way move like links to files that are there
	lookup.Pending = s.isReserved
	op, err := s.validateMove(lookup, req)
	if err != nil {
		return nil, nil, err
	}
	op.user = user

	result := &MoveResult{
		DryRun:    op.dryRun,
		Type:      op.itemType,
		ID:        op.oldID,
		OldID:     op.oldID,
		NewID:     op.oldID,
		OldPath:   op.oldRel,
		NewPath:   op.newRel,
		Moved:     s.movedItems(lookup, op),
		Documents: []DocumentChange{},
		Config:    []references.ConfigEdit{},
	}

	changes, err := s.applyMoveLocked(op, lookup, result)
	if err != nil || op.dryRun {
		return result, nil, err
	}
	newLookup := references.NewTreeLookup(tm.Root())
	switch op.itemType {
	case wiki.TypeSection:
		result.Item = newLookup.Sections[op.newRel]
	case wiki.TypeDocument:
		result.Item = newLookup.Documents[op.newRel]
	case wiki.TypeResource:
		result.Item = newLookup.Resources[op.newRel]
	}
	unlock()

	completed := &CompletedMove{ItemType: op.itemType, OldRel: op.oldRel, NewRel: op.newRel, Rename: op.rename, User: op.user}
	for _, pd := range changes {
		completed.ChangedPaths = append(completed.ChangedPaths, pd.newRel)
	}
	return result, completed, nil
}

// validateMove checks a move request against the tree
func (s *SyncServer) validateMove(lookup *references.TreeLookup, req *MoveRequest) (*moveOp, error) {
	tm := s.treeManager
	switch req.Type {
	case wiki.TypeSection, wiki.TypeDocument, wiki.TypeResource:
	default:
		return nil, badMove(MoveReasonInvalidType, "type must be section, document or resource")
	}
	if req.Type == wiki.TypeSection && req.ID == wiki.RootSectionID {
		return nil, badMove(MoveReasonRoot, "the root section cannot be moved")
	}
	item := lookup.Item(req.ID)
	if item == nil || item.Type != req.Type {
		return nil, &MoveError{Kind: MoveNotFound}
	}
	oldRel, currentName := item.Path, item.Name

	currentParent := path.Dir(oldRel)
	if currentParent == "." {
		currentParent = ""
	}
	parentRel := currentParent
	if req.Parent != "" {
		parent := tm.GetSection(req.Parent)
		if parent == nil {
			return nil, &MoveError{Kind: MoveNotFound, Message: "unknown target section " + req.Parent}
		}
		parentRel = parent.RelPath
	}

	name := currentName
	if req.Name != "" {
		name = req.Name
	}
	if err := wiki.ValidateName(name); err != nil {
		return nil, badMove(MoveReasonInvalidName, err.Error())
	}
	fileName := name
	if req.Type == wiki.TypeDocument {
		fileName += wiki.MarkdownFileExtension
	}
	newRel := path.Join(parentRel, fileName)

	if req.Type == wiki.TypeSection && wiki.IsInside(parentRel, oldRel) {
		return nil, badMove(MoveReasonIntoItself, "a section cannot be moved into itself or a section below it")
	}
	blocked := tm.BlockedPaths()
	reserved := ""
	for _, moved := range s.movedItems(lookup, &moveOp{itemType: req.Type, oldRel: oldRel, newRel: newRel}) {
		if slices.Contains(blocked, moved.NewPath) {
			return nil, badMove(MoveReasonBlacklisted, moved.NewPath+" is on the blacklist or an extra_css file")
		}
		// a file or page may not take the folder a pending file needs, also inside a moved
		// folder; a folder may, like CreateSection, as long as nothing it holds lands on a
		// reserved path
		if reserved == "" && (s.isReserved(moved.NewPath) ||
			moved.Type != wiki.TypeSection && s.reservations != nil && s.reservations.Blocks(moved.NewPath)) {
			reserved = moved.NewPath
		}
	}
	if newRel == oldRel {
		return nil, badMove(MoveReasonNoChange, "the item is already there")
	}
	newAbs := filepath.Join(tm.RootPath(), filepath.FromSlash(newRel))
	oldAbs := filepath.Join(tm.RootPath(), filepath.FromSlash(oldRel))
	if exists, err := wiki.FileExists(newAbs); err != nil {
		return nil, err
	} else if exists && !sameFile(oldAbs, newAbs) {
		return nil, &MoveError{Kind: MoveConflict, Message: newRel + " already exists",
			Details: map[string]any{"reason": MoveReasonExists, "path": newRel}}
	} else if reserved != "" {
		// a reserved path is taken: a file is on its way there, see docs/offline-resources.md
		return nil, &MoveError{Kind: MoveConflict, Message: reserved + " is reserved for a file on its way",
			Details: map[string]any{"reason": MoveReasonExists, "path": reserved, "reserved": true}}
	}

	return &moveOp{
		itemType: req.Type,
		oldID:    req.ID,
		oldRel:   oldRel,
		newRel:   newRel,
		oldAbs:   oldAbs,
		newAbs:   newAbs,
		rename:   parentRel == currentParent,
		dryRun:   req.DryRun,
		refs:     req.UpdateReferences == nil || *req.UpdateReferences,
	}, nil
}

// SetAfterMoveRename sets a function that runs in every move right after the rename on disk,
// before the item registry records it. Only for tests: a tree build there must keep the ids.
func (s *SyncServer) SetAfterMoveRename(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.afterMoveRename = f
}

// SetDuringMoveUndo sets a function that runs while a failed move is undone, between the registry
// update and the rename back, with the build lock held. For tests.
func (s *SyncServer) SetDuringMoveUndo(f func()) {
	s.duringMoveUndo = f
}

// sameFile reports whether two paths name the same file (a change of case on a case-insensitive
// file system)
func sameFile(a, b string) bool {
	ia, err := os.Stat(a)
	if err != nil {
		return false
	}
	ib, err := os.Stat(b)
	return err == nil && os.SameFile(ia, ib)
}

// movedItems lists the item and, for a section, everything inside it, sorted by old path
func (s *SyncServer) movedItems(lookup *references.TreeLookup, op *moveOp) []MovedItem {
	var out []MovedItem
	add := func(itemType string, rel string) {
		id := ""
		if item := lookup.ItemAt(itemType, rel); item != nil {
			id = item.ID
		}
		out = append(out, MovedItem{
			Type:    itemType,
			ID:      id,
			OldID:   id,
			NewID:   id,
			OldPath: rel,
			NewPath: op.mapPath(rel),
		})
	}
	if op.itemType != wiki.TypeSection {
		add(op.itemType, op.oldRel)
		return out
	}
	for p := range lookup.Sections {
		if wiki.IsInside(p, op.oldRel) {
			add(wiki.TypeSection, p)
		}
	}
	for p := range lookup.Documents {
		if wiki.IsInside(p, op.oldRel) {
			add(wiki.TypeDocument, p)
		}
	}
	for p := range lookup.Resources {
		if wiki.IsInside(p, op.oldRel) {
			add(wiki.TypeResource, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].OldPath < out[j].OldPath })
	return out
}

// plannedDocument is a document whose references change
type plannedDocument struct {
	doc     *wiki.Document
	oldRel  string
	newRel  string
	session *docSession
	// temporary sessions were loaded for the move and are unloaded afterwards
	temporary bool
	text      string
	edits     []references.TextEdit
	fork      *automerge.Doc
}

// moveConfig is the change of mkdocs.yml of a move
type moveConfig struct {
	file   string
	before []byte
	after  string
	edits  []references.ConfigEdit
}

// planMoveConfig computes the change of mkdocs.yml. A missing file means no change.
func (s *SyncServer) planMoveConfig(op *moveOp) *moveConfig {
	config := &moveConfig{file: s.treeManager.ConfigFile()}
	content, err := os.ReadFile(config.file)
	if err != nil || !op.refs {
		return config
	}
	config.before = content
	config.after, config.edits = references.ConfigEdits(string(content), filepath.Base(config.file), op.mapPath)
	return config
}

// planReferences finds the documents whose references change, from the live text of loaded
// documents
func (s *SyncServer) planReferences(op *moveOp, lookup *references.TreeLookup) []*plannedDocument {
	if !op.refs {
		return nil
	}
	var planned []*plannedDocument
	for _, d := range lookup.DocumentList {
		pd := &plannedDocument{doc: d, oldRel: d.RelPath, newRel: op.mapPath(d.RelPath), session: s.sessions[d.RelPath]}
		text, err := s.documentTextLocked(pd)
		if err != nil {
			log.Printf("Move: not updating the references of %s: %v", d.RelPath, err)
			continue
		}
		if edits := references.ReferenceEdits(text, pd.oldRel, pd.newRel, lookup, op.mapPath); len(edits) > 0 {
			pd.text, pd.edits = text, edits
			planned = append(planned, pd)
		}
	}
	return planned
}

// applyMoveLocked plans the move and, unless it is a dry run, applies it: the rename on disk,
// the Automerge state, the reference edits, mkdocs.yml and the redirects. Caller holds s.mu and
// the tree's fsLock. It returns the documents whose text changed.
func (s *SyncServer) applyMoveLocked(op *moveOp, lookup *references.TreeLookup, result *MoveResult) ([]*plannedDocument, error) {
	planned := s.planReferences(op, lookup)
	config := s.planMoveConfig(op)
	if config.edits != nil {
		result.Config = config.edits
	}

	if op.dryRun {
		for _, pd := range planned {
			result.Documents = append(result.Documents, s.documentChange(pd, references.LineEdits(pd.text, pd.edits)))
		}
		sortDocumentChanges(result.Documents)
		return nil, nil
	}

	sessions, err := s.moveSessions(op, planned)
	if err != nil {
		return nil, err
	}
	// sorted, so two moves cannot deadlock
	for _, pd := range sessions {
		pd.session.mu.Lock()
	}
	unlockSessions := func() {
		for _, pd := range sessions {
			pd.session.mu.Unlock()
		}
	}

	changed, err := s.prepareSessionsLocked(sessions, op, lookup)
	if err == nil {
		err = s.moveOnDisk(op, config, result.Moved, sessions)
	}
	if err != nil {
		unlockSessions()
		s.releaseLocked(sessions)
		return nil, err
	}

	// nothing can fail from here on
	for _, pd := range sessions {
		s.finishSessionLocked(pd, op, result)
	}
	// the tree knows the new paths before the clients see the rewritten links: a client that
	// loads a moved image right away must not get a 404
	s.treeManager.CreateItemTree()
	for _, pd := range sessions {
		s.announceSessionLocked(pd)
	}
	unlockSessions()
	s.releaseLocked(sessions)
	sortDocumentChanges(result.Documents)
	return changed, nil
}

// moveSessions returns the sessions of a move, sorted by path: the documents with changing
// references, loaded if needed, and the loaded documents that move. Caller holds s.mu.
func (s *SyncServer) moveSessions(op *moveOp, planned []*plannedDocument) ([]*plannedDocument, error) {
	var sessions []*plannedDocument
	for _, pd := range planned {
		if pd.session == nil {
			session, err := s.loadSession(pd.oldRel, pd.doc.Path, pd.doc.ID)
			if err != nil {
				s.releaseLocked(sessions)
				return nil, fmt.Errorf("unable to open %s: %w", pd.oldRel, err)
			}
			pd.session, pd.temporary = session, true
		}
		sessions = append(sessions, pd)
	}
	for p, session := range s.sessions {
		if wiki.IsInside(p, op.oldRel) && !slices.ContainsFunc(sessions, func(pd *plannedDocument) bool { return pd.session == session }) {
			sessions = append(sessions, &plannedDocument{oldRel: p, newRel: op.mapPath(p), session: session})
		}
	}
	sort.Slice(sessions, func(i, j int) bool { return sessions[i].oldRel < sessions[j].oldRel })
	return sessions, nil
}

// prepareSessionsLocked flushes the sessions, so disk, Automerge state and text agree before
// anything moves, and prepares the reference edits on the current text: clients may have edited
// since the plan. It returns the documents with edits. Caller holds the session locks.
func (s *SyncServer) prepareSessionsLocked(sessions []*plannedDocument, op *moveOp, lookup *references.TreeLookup) ([]*plannedDocument, error) {
	var changed []*plannedDocument
	for _, pd := range sessions {
		if pd.session.closed {
			return nil, fmt.Errorf("%s was closed during the move", pd.oldRel)
		}
		pd.session.flushLocked()
		if pd.doc == nil {
			continue
		}
		text, err := pd.session.text()
		if err != nil {
			return nil, err
		}
		pd.text = text
		pd.edits = references.ReferenceEdits(text, pd.oldRel, pd.newRel, lookup, op.mapPath)
		if len(pd.edits) == 0 {
			continue
		}
		if pd.fork, err = s.prepareRewrite(pd, op); err != nil {
			return nil, fmt.Errorf("unable to update the references of %s: %w", pd.oldRel, err)
		}
		changed = append(changed, pd)
	}
	return changed, nil
}

// moveOnDisk renames the item, records the new paths in the item registry, moves its Automerge
// state and writes mkdocs.yml. On failure everything that was done is undone.
func (s *SyncServer) moveOnDisk(op *moveOp, config *moveConfig, moved []MovedItem, sessions []*plannedDocument) error {
	accountID := ""
	if op.user != nil {
		accountID = op.user.ID
	}
	registry := s.treeManager.Registry()
	// announced before the rename, so a tree build in between keeps the ids, see
	// docs/stable-ids.md section 4
	regOp, err := registry.BeginMove(op.itemType, op.oldRel, op.newRel, accountID)
	if err != nil {
		return err
	}
	// how far the move got, for a panic: before the rename, renamed, applied to the registry
	const (
		stageBegun = iota
		stageRenamed
		stageApplied
	)
	stage := stageBegun
	var undoRename func()
	defer func() {
		// a panic must not leave the op behind: ops do not expire while the server runs
		if p := recover(); p != nil {
			switch stage {
			case stageBegun:
				registry.Cancel(regOp)
			case stageRenamed:
				undoRename()
			default:
				// the item is at its new path on disk and in the registry
				registry.Done(regOp)
			}
			panic(p)
		}
	}()
	reserved := s.reservedBelow(op)
	undoRename = func() {
		// the registry and the rename back under the build lock: a build in between would see
		// the items at their new paths without the op and give them new ids
		s.treeManager.WithBuildLock(func() {
			registry.Cancel(regOp)
			if s.duringMoveUndo != nil {
				s.duringMoveUndo()
			}
			if err := os.Rename(op.newAbs, op.oldAbs); err != nil {
				log.Printf("Unable to undo the move of %s: %v", op.oldRel, err)
			}
		})
	}
	// the rename: one rename(2), nothing changed before it
	if err = os.Rename(op.oldAbs, op.newAbs); err != nil {
		registry.Cancel(regOp)
		return err
	}
	stage = stageRenamed
	if s.afterMoveRename != nil {
		s.afterMoveRename()
	}
	// the files on their way move along: links to their old paths are repaired like links to
	// moved items. Recorded before Apply, so their rows are written in its transaction.
	for _, r := range reserved {
		registry.RecordMove(regOp, wiki.TypeResource, r.id, r.path, op.mapPath(r.path))
	}
	if err = registry.Apply(regOp); err != nil {
		undoRename()
		return err
	}
	stage = stageApplied
	undoState := func() {
		if err := s.store.Move(op.newRel, op.oldRel); err != nil {
			log.Printf("Unable to undo the state move of %s: %v", op.oldRel, err)
		}
		undoRename()
	}
	if err = s.store.Move(op.oldRel, op.newRel); err != nil {
		undoState()
		return err
	}
	configChanges := len(config.edits) > 0
	if configChanges {
		if err := wiki.WriteFile(config.file, []byte(config.after)); err != nil {
			undoState()
			return err
		}
	}
	if s.reservations != nil {
		// the files on their way into the moved folder go along, see docs/offline-resources.md
		s.reservations.Move(op.oldRel, op.newRel)
		// rename records read links of a moved page from its old path only if they are older
		for _, m := range moved {
			if m.Type != wiki.TypeDocument {
				continue
			}
			if meta := s.store.Meta(m.NewPath); meta != nil && s.reservations.HasRenameRecords(meta.UUID) {
				s.reservations.PageMoved(meta.UUID, s.movedPageHeads(m, sessions))
			}
		}
	}
	// the op ends when everything is lined up: a crash before this lines up the rest at the start
	registry.Done(regOp)
	return nil
}

// movedPageHeads returns the heads of a moved document at the move, for its rename records: those
// of its open session (the move holds its lock), else those of its stored state. nil when the
// state cannot be read: then no link of the page is read from its old path any more.
func (s *SyncServer) movedPageHeads(m MovedItem, sessions []*plannedDocument) []string {
	for _, pd := range sessions {
		if pd.oldRel == m.OldPath {
			return formatHeads(pd.session.doc.Heads())
		}
	}
	return s.storedHeads(m.NewPath)
}

// finishSessionLocked moves a session to the new path of its document and merges the reference
// edits. Its id and its connections stay. announceSessionLocked tells the clients. Caller holds
// s.mu and the session lock.
func (s *SyncServer) finishSessionLocked(pd *plannedDocument, op *moveOp, result *MoveResult) {
	session := pd.session
	if pd.newRel != pd.oldRel {
		session.meta.Path = pd.newRel
		session.absPath = filepath.Join(s.treeManager.RootPath(), filepath.FromSlash(pd.newRel))
		if !pd.temporary {
			delete(s.sessions, pd.oldRel)
			s.sessions[pd.newRel] = session
		}
	}
	if pd.fork != nil {
		if _, err := session.doc.Merge(pd.fork); err != nil {
			log.Printf("Unable to merge the reference updates of %s: %v", pd.newRel, err)
		} else {
			session.meta.LastChange = time.Now().UTC()
			if s.changeRecorder != nil && op.user != nil {
				s.changeRecorder.RecordChanges(pd.newRel, map[string]int{op.user.ID: 1})
			}
			session.dirty = true
			result.Documents = append(result.Documents, s.documentChange(pd, references.LineEdits(pd.text, pd.edits)))
		}
	}
	// written now, so the commit holds the new text
	session.flushLocked()
}

// announceSessionLocked sends the reference edits of a finished session to its clients. A moved
// document keeps its id, so its connections stay open. Caller holds s.mu and the session lock.
func (s *SyncServer) announceSessionLocked(pd *plannedDocument) {
	pd.session.broadcastSyncLocked()
}

// documentTextLocked returns the live text of a loaded document, otherwise the file content
func (s *SyncServer) documentTextLocked(pd *plannedDocument) (string, error) {
	if pd.session != nil {
		pd.session.mu.Lock()
		defer pd.session.mu.Unlock()
		if !pd.session.closed {
			return pd.session.text()
		}
	}
	data, err := os.ReadFile(pd.doc.Path)
	return string(data), err
}

// prepareRewrite applies the reference edits to a fork of the document, as a change of a new
// server actor. The fork is merged only when the whole move succeeds. Caller holds the session lock.
func (s *SyncServer) prepareRewrite(pd *plannedDocument, op *moveOp) (*automerge.Doc, error) {
	fork, err := pd.session.forkForServerChangeLocked(ActorUserServer)
	if err != nil {
		return nil, err
	}
	if err = references.SpliceEdits(fork.Path(ContentKey).Text(), pd.text, pd.edits); err != nil {
		return nil, err
	}
	got, err := ContentText(fork)
	if err != nil {
		return nil, err
	}
	if got != references.ApplyEdits(pd.text, pd.edits) {
		return nil, errors.New("the reference updates do not apply cleanly")
	}
	username := ""
	if op.user != nil {
		username = " by " + op.user.Username
	}
	if _, err = fork.Commit("update references after moving " + op.oldRel + " to " + op.newRel + username); err != nil {
		return nil, err
	}
	return fork, nil
}

// releaseLocked unloads the temporary sessions of a move. Caller holds s.mu.
func (s *SyncServer) releaseLocked(sessions []*plannedDocument) {
	for _, pd := range sessions {
		if !pd.temporary {
			continue
		}
		pd.session.mu.Lock()
		if pd.session.dirty {
			// keep it loaded until the flush succeeds
			s.sessions[pd.session.meta.Path] = pd.session
			pd.session.scheduleFlushLocked()
		} else {
			pd.session.snapshotAuthorshipLocked()
			pd.session.closed = true
		}
		pd.session.mu.Unlock()
	}
}

func (s *SyncServer) documentChange(pd *plannedDocument, edits []references.LineEdit) DocumentChange {
	id := ""
	if pd.doc != nil {
		id = pd.doc.ID
	} else if pd.session != nil {
		id = pd.session.docID
	}
	return DocumentChange{
		DocumentID:    id,
		NewDocumentID: id,
		Path:          pd.oldRel,
		NewPath:       pd.newRel,
		Edits:         edits,
	}
}

func sortDocumentChanges(changes []DocumentChange) {
	sort.Slice(changes, func(i, j int) bool { return changes[i].NewPath < changes[j].NewPath })
}
