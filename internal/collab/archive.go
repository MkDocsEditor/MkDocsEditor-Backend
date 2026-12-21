package collab

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/metrics"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
	automerge "github.com/automerge/automerge-go"
)

// Changes of clients of an archived epoch: the one-shot upload, the transfer into the epoch that
// replaced it, and the maintenance of the archives. See docs/sync-protocol.md "Changes against
// an archived epoch".

const (
	// archiveUploadTimeout limits the exchange with a client of an archived epoch
	archiveUploadTimeout = 60 * time.Second
	// maxArchiveRounds limits the rounds of missing changes
	maxArchiveRounds = 64
	// archiveCooldown is the pause of an account after an exchange that needed rounds of
	// missing changes or gave up: it held the only archive slot meanwhile
	archiveCooldown = time.Minute
)

var (
	// errGiveUp ends an upload without saving anything of it: the client takes the coarse path
	errGiveUp = errors.New("the upload is given up")
	// errDocumentDeleted is a transfer whose document is deleted: it waits for a restore
	errDocumentDeleted = errors.New("the document is deleted")
)

// transferGroup is the text change of consecutive changes of one actor
type transferGroup struct {
	actor  string
	at     time.Time
	before string
	after  string
}

// documentMeta returns a copy of the meta of a document: of its session if it is loaded, else
// the saved one. nil if it has no state.
func (s *SyncServer) documentMeta(d *wiki.Document) *DocumentMeta {
	rel, err := s.relPath(d.Path)
	if err != nil {
		return nil
	}
	s.mu.Lock()
	session := s.sessions[rel]
	s.mu.Unlock()
	if session != nil {
		session.mu.Lock()
		defer session.mu.Unlock()
		if !session.closed {
			return copyMeta(session.meta)
		}
	}
	return s.store.Meta(rel)
}

// archivedEpochOf returns the uuid of a document if the epoch is one that a compaction of it
// replaced and whose archive exists
func (s *SyncServer) archivedEpochOf(d *wiki.Document, epoch string) (string, bool) {
	meta := s.documentMeta(d)
	if meta == nil || epoch == "" || meta.Epoch == epoch || !slices.Contains(meta.PreviousEpochs, epoch) {
		return "", false
	}
	if s.store.ArchiveMetaOf(meta.UUID, epoch) == nil {
		return "", false
	}
	return meta.UUID, true
}

// archiveUpload is the state of the exchange with a client of an archived epoch
type archiveUpload struct {
	scan    *docScan
	meta    *ArchiveMeta
	doc     *automerge.Doc
	slots   bool
	pending map[string]*automerge.Change
	// loaded is true once the exchange loaded the archive; cooling forbids that, see
	// beginUpload
	loaded  bool
	cooling bool
}

// release gives the slots back
func (u *archiveUpload) release() {
	if u.slots {
		<-archiveLoad
		<-loadSlots
		u.slots = false
	}
	u.doc = nil
}

// acquireArchiveSlots takes a slot of loadSlots and the archive slot. It returns false when the
// server stops.
func (s *SyncServer) acquireArchiveSlots() bool {
	select {
	case loadSlots <- struct{}{}:
	case <-s.stop:
		return false
	}
	select {
	case archiveLoad <- struct{}{}:
		return true
	case <-s.stop:
		<-loadSlots
		return false
	}
}

// mergeArchived runs the exchange with a client of an archived epoch: it asks for the client's
// changes, merges them into the archive and carries them over. It returns the heads for
// baseHeads, nil when the client takes the coarse path, and false when the connection must
// close.
func (c *wsConn) mergeArchived(documentID string, uuid string, epoch string) ([]string, bool) {
	s := c.server
	cooling, ok := s.beginUpload(c.user.ID, uuid)
	if !ok {
		c.sendError(ErrCodeRateLimited, "another upload of changes against this archived epoch runs: try again later")
		c.close(CloseTryAgainLater, "upload busy")
		return nil, false
	}
	u := &archiveUpload{scan: &docScan{lim: syncMessageLimits()}, pending: map[string]*automerge.Change{}, cooling: cooling}
	defer u.release()
	heads, ok, rounds := c.exchangeArchived(u, documentID, uuid, epoch)
	// costly: it held the archive slot through rounds of missing changes, or loaded the
	// archive for nothing, or the client dropped out in the middle
	costly := rounds > 1 || rounds >= 1 && heads == nil && (u.loaded || !ok)
	s.endUpload(c.user.ID, uuid, costly)
	return heads, ok
}

// beginUpload starts the archive exchange of an account for a uuid. ok is false while another
// exchange of the account for the uuid runs; exchanges for other pages may run at the same time,
// as when a client returns to many pages that were compacted together. cooling is true during
// the pause after a costly exchange of the account: the cheap answers still work, but an
// exchange that would load an archive gives up to the coarse path.
func (s *SyncServer) beginUpload(accountID string, uuid string) (cooling bool, ok bool) {
	h := &s.history
	h.uploadsMu.Lock()
	defer h.uploadsMu.Unlock()
	if h.uploads == nil {
		h.uploads = map[string]*accountUploads{}
	}
	u := h.uploads[accountID]
	if u == nil {
		u = &accountUploads{active: map[string]bool{}}
		h.uploads[accountID] = u
	}
	if u.active[uuid] {
		return false, false
	}
	u.active[uuid] = true
	return time.Now().Before(u.until), true
}

// endUpload ends an archive exchange, with a pause of the account after a costly one
func (s *SyncServer) endUpload(accountID string, uuid string, costly bool) {
	h := &s.history
	h.uploadsMu.Lock()
	defer h.uploadsMu.Unlock()
	u := h.uploads[accountID]
	delete(u.active, uuid)
	if costly {
		u.until = time.Now().Add(archiveCooldown)
	} else if len(u.active) == 0 && time.Now().After(u.until) {
		delete(h.uploads, accountID)
	}
}

// exchangeArchived is mergeArchived after the check of the account; it also returns the
// rounds the exchange took
func (c *wsConn) exchangeArchived(u *archiveUpload, documentID string, uuid string, epoch string) ([]string, bool, int) {
	s := c.server
	lock := s.archiveLock(uuid)
	lock.Lock()
	defer lock.Unlock()
	u.meta = s.store.ArchiveMetaOf(uuid, epoch)
	if u.meta == nil {
		// expired meanwhile
		return nil, true, 0
	}
	c.send(&ArchivedEpochMessage{Type: MsgArchivedEpoch, DocumentID: documentID, Epoch: epoch, ArchiveHeads: u.meta.Heads})
	deadline := time.Now().Add(s.ArchiveUploadTimeout)
	for round := 1; ; round++ {
		msg, ok := c.readArchivedChanges(deadline)
		if !ok {
			return nil, false, round
		}
		if msg == nil {
			log.Printf("%s: gave up the changes of %s against the archived epoch %s: timeout", c.clientID, c.user.Username, epoch)
			return nil, true, round
		}
		if msg.Epoch != epoch {
			c.fail(CloseProtocolError, ErrCodeBadRequest, "archived-changes for another epoch")
			return nil, false, round
		}
		heads, missing, err := c.receiveArchived(u, msg, round)
		switch {
		case errors.Is(err, errGiveUp):
			log.Printf("%s: gave up the changes of %s against the archived epoch %s", c.clientID, c.user.Username, epoch)
			return nil, true, round
		case errors.Is(err, errBadUpload):
			c.fail(CloseProtocolError, ErrCodeBadRequest, err.Error())
			return nil, false, round
		case err != nil:
			log.Printf("%s: unable to merge the changes of %s against the archived epoch %s: %v", c.clientID, c.user.Username, epoch, err)
			c.fail(CloseInternalError, ErrCodeInternal, "unable to merge the changes of the archived epoch")
			return nil, false, round
		}
		if len(missing) > 0 {
			if round >= maxArchiveRounds {
				log.Printf("%s: gave up the changes of %s against the archived epoch %s after %d rounds", c.clientID, c.user.Username, epoch, round)
				return nil, true, round
			}
			c.send(&ArchivedEpochMessage{Type: MsgArchivedEpoch, DocumentID: documentID, Epoch: epoch, ArchiveHeads: u.meta.Heads, Missing: missing})
			continue
		}
		if heads == nil {
			// complete: transfer
			next, err := s.transferArchive(uuid, u.meta, u.doc, u.orderedPending())
			if err == nil && next != "" {
				// a chain: only one archive in memory at a time
				u.doc = nil
				err = s.transferStored(uuid, next)
			}
			if err != nil {
				metrics.DocumentArchiveTransfers.WithLabelValues(metrics.ResultError).Inc()
				log.Printf("%s: unable to transfer the changes of the archived epoch %s of %s: %v", c.clientID, epoch, uuid, err)
				c.fail(CloseInternalError, ErrCodeInternal, "unable to merge the changes of the archived epoch")
				return nil, false, round
			}
			metrics.DocumentArchiveTransfers.WithLabelValues(metrics.ResultOK).Inc()
			s.refreshArchiveGauges()
			heads = msg.Heads
		}
		return heads, true, round
	}
}

// errBadUpload is an archived-changes message that is malformed
var errBadUpload = errors.New("invalid archived-changes")

// readArchivedChanges reads messages until archived-changes, ignoring everything else. It
// returns nil and true when the deadline passed, false when the connection ended.
func (c *wsConn) readArchivedChanges(deadline time.Time) (*ArchivedChangesMessage, bool) {
	for {
		limit := min(time.Until(deadline), c.server.HeartbeatTimeout)
		if limit <= 0 {
			return nil, true
		}
		_ = c.ws.SetReadDeadline(time.Now().Add(limit))
		_, data, err := c.ws.ReadMessage()
		if err != nil {
			var netErr interface{ Timeout() bool }
			if errors.As(err, &netErr) && netErr.Timeout() {
				if !time.Now().Before(deadline) {
					return nil, true
				}
				metrics.WebsocketHeartbeatTimeouts.Inc()
				c.close(CloseHeartbeatTimout, "heartbeat timeout")
			}
			return nil, false
		}
		var base MessageBase
		if err = json.Unmarshal(data, &base); err != nil {
			c.fail(CloseProtocolError, ErrCodeBadRequest, "invalid JSON")
			return nil, false
		}
		if base.Type != MsgArchivedChanges {
			// sync-request and presence wait for initial-content, heartbeats keep it alive
			continue
		}
		var m ArchivedChangesMessage
		if err = json.Unmarshal(data, &m); err != nil {
			c.fail(CloseProtocolError, ErrCodeBadRequest, "invalid archived-changes")
			return nil, false
		}
		return &m, true
	}
}

// receiveArchived takes one archived-changes message. It returns the heads for baseHeads when
// nothing needs to be merged, the hashes the archive still lacks, or neither when the changes
// are complete and wait in u for the transfer.
func (c *wsConn) receiveArchived(u *archiveUpload, msg *ArchivedChangesMessage, round int) ([]string, []string, error) {
	s := c.server
	raw, err := base64.StdEncoding.DecodeString(msg.Changes)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: changes is not base64", errBadUpload)
	}
	if _, err = parseHeads(msg.Heads); err != nil || len(msg.Heads) == 0 {
		return nil, nil, fmt.Errorf("%w: invalid heads", errBadUpload)
	}
	// format and size only: the actors are checked for the changes the archive lacks
	chunks, err := scanChangeChunks(raw, u.scan)
	if err != nil {
		if isScanLimit(err) {
			log.Printf("%s: %v", c.clientID, err)
			return nil, nil, errGiveUp
		}
		return nil, nil, fmt.Errorf("%w: %v", errBadUpload, err)
	}
	if round == 1 && u.meta.Transferred && sameHeadStrings(msg.Heads, u.meta.Heads) {
		return msg.Heads, nil, nil
	}
	changes := make([]*automerge.Change, 0, len(chunks))
	for _, chunk := range chunks {
		ch, err := automerge.LoadChange(chunk)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: a change cannot be read", errBadUpload)
		}
		// before the archive is loaded, so invalid uploads cost no load
		if err := ValidateActorID(ch.ActorID()); err != nil {
			return nil, nil, fmt.Errorf("%w: %v", errBadUpload, err)
		}
		changes = append(changes, ch)
	}
	if u.doc == nil {
		if u.cooling {
			log.Printf("%s: %s uploads against an archived epoch during the pause after a costly upload", c.clientID, c.user.Username)
			return nil, nil, errGiveUp
		}
		if !s.acquireArchiveSlots() {
			return nil, nil, errors.New("server is shutting down")
		}
		u.slots, u.loaded = true, true
		meta, state, err := s.store.LoadArchive(u.meta.UUID, u.meta.Epoch)
		if err != nil {
			return nil, nil, err
		}
		if u.doc, err = automerge.Load(state); err != nil {
			return nil, nil, err
		}
		u.meta = meta
	}
	for _, ch := range changes {
		if _, err := u.doc.Change(ch.Hash()); err == nil {
			continue
		}
		u.pending[ch.Hash().String()] = ch
	}
	known := func(h automerge.ChangeHash) bool {
		if _, ok := u.pending[h.String()]; ok {
			return true
		}
		_, err := u.doc.Change(h)
		return err == nil
	}
	missing := map[string]bool{}
	for _, ch := range u.pending {
		for _, dep := range ch.Dependencies() {
			if !known(dep) {
				missing[dep.String()] = true
			}
		}
	}
	if len(missing) > 0 {
		out := make([]string, 0, len(missing))
		for h := range missing {
			out = append(out, h)
		}
		slices.Sort(out)
		return nil, out, nil
	}
	// the heads the client names must be in the archive after the merge, or baseHeads would
	// not hold
	heads, _ := parseHeads(msg.Heads)
	for _, h := range heads {
		if !known(h) {
			return nil, nil, errGiveUp
		}
	}
	// the actors last, after every other check, and the owners before any binding, so a
	// give-up for another account's actor binds nothing. Only a Bind that fails afterwards (an
	// invalid id, or a race with another binding of the same id) can leave earlier actors of
	// this upload bound to the account: they are its own client's, so that is harmless. A
	// change of another user's actor is not refused like in a sync message: an honest client
	// has it when the server lost it in a crash, and would be refused on every reconnect. It
	// takes the coarse path instead.
	actors := map[string]bool{}
	for _, ch := range u.pending {
		actors[ch.ActorID()] = true
	}
	for actor := range actors {
		if owner := s.actors.Owner(actor); owner != "" && owner != c.user.ID {
			log.Printf("%s: the changes of %s against the archived epoch contain changes of the actor %s of %s", c.clientID, c.user.Username, actor, owner)
			return nil, nil, errGiveUp
		}
	}
	for actor := range actors {
		if _, err := s.actors.Bind(actor, c.user.ID); err != nil {
			log.Printf("%s: unable to bind the actor %s of the changes against the archived epoch: %v", c.clientID, actor, err)
			return nil, nil, errGiveUp
		}
	}
	return nil, nil, nil
}

// orderedPending returns the pending changes in causal order
func (u *archiveUpload) orderedPending() []*automerge.Change {
	return causalOrder(u.pending)
}

// causalOrder sorts changes so that every change comes after the changes it depends on
func causalOrder(changes map[string]*automerge.Change) []*automerge.Change {
	keys := make([]string, 0, len(changes))
	for k := range changes {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]*automerge.Change, 0, len(changes))
	done := map[string]bool{}
	var visit func(k string)
	visit = func(k string) {
		if done[k] {
			return
		}
		done[k] = true
		ch := changes[k]
		for _, dep := range ch.Dependencies() {
			if _, ok := changes[dep.String()]; ok {
				visit(dep.String())
			}
		}
		out = append(out, ch)
	}
	for _, k := range keys {
		visit(k)
	}
	return out
}

// scanChangeChunks checks concatenated change chunks with the scan of the format, adding to the
// counts of earlier calls, and returns the chunks
func scanChangeChunks(data []byte, s *docScan) ([][]byte, error) {
	var chunks [][]byte
	for len(data) > 0 {
		if s.counts.changes >= s.lim.changes {
			return nil, fmt.Errorf("more than %d changes: %w", s.lim.changes, errScanLimit)
		}
		if len(data) < 9 || data[8] != chunkChange && data[8] != chunkCompressed {
			return nil, errors.New("not a change chunk")
		}
		rest, err := s.chunk(data)
		if err != nil {
			return nil, err
		}
		chunks = append(chunks, data[:len(data)-len(rest)])
		data = rest
	}
	return chunks, nil
}

// transferArchive carries the changes of an archived epoch over into the epoch that replaced
// it. newChanges are changes the archive does not have yet, in causal order; they are added to
// doc. When the epoch that replaced it is archived too, it returns that epoch, whose archive
// then has to transfer onward (transferStored). The caller holds the archive lock of the uuid
// and the archive slots.
func (s *SyncServer) transferArchive(uuid string, meta *ArchiveMeta, doc *automerge.Doc, newChanges []*automerge.Change) (string, error) {
	start := time.Now()
	current := s.store.ByUUID(uuid)
	if current == nil {
		return "", errDocumentDeleted
	}
	target := meta.ReplacedBy
	live := target == current.Epoch
	if !live && !slices.Contains(current.PreviousEpochs, target) {
		return "", fmt.Errorf("the epoch %s that replaced %s is unknown", target, meta.Epoch)
	}
	markerHeads, err := s.peekMarker(uuid, current, target, meta.Epoch)
	if err != nil {
		return "", err
	}
	groups, err := computeGroups(doc, markerHeads, newChanges)
	if err != nil {
		return "", err
	}
	archiveHeads := doc.Heads()
	if len(groups) == 0 && sameHeads(archiveHeads, markerHeads) {
		if !meta.Transferred {
			meta.Transferred, meta.Failures = true, 0
			if err = s.store.SaveArchive(meta, nil); err != nil {
				return "", err
			}
		}
		return s.chainNext(uuid, target, live), nil
	}
	// the archive first: a crash before the target is saved transfers again from the marker
	meta.Heads, meta.Transferred = formatHeads(archiveHeads), false
	if err = s.store.SaveArchive(meta, doc.Save()); err != nil {
		return "", err
	}
	if live {
		err = s.transferIntoLive(uuid, current.Path, target, meta.Epoch, markerHeads, groups, archiveHeads)
	} else {
		err = s.transferIntoArchive(uuid, target, meta.Epoch, markerHeads, groups, archiveHeads)
	}
	if err != nil {
		return "", err
	}
	meta.Transferred, meta.Failures = true, 0
	if err = s.store.SaveArchive(meta, nil); err != nil {
		return "", err
	}
	s.logSyncEvent(SyncEvent{Kind: SyncEventArchiveTransfer, Path: current.Path, Changes: len(groups), DurationMs: milliseconds(start)})
	return s.chainNext(uuid, target, live), nil
}

// chainNext returns the archived epoch a transfer has to continue with: the target if it is
// archived and has not transferred everything yet
func (s *SyncServer) chainNext(uuid string, target string, live bool) string {
	if live {
		return ""
	}
	if next := s.store.ArchiveMetaOf(uuid, target); next != nil && !next.Transferred {
		return target
	}
	return ""
}

// transferStored loads archived epochs and transfers what they have not transferred yet,
// following a chain one archive at a time. The caller holds the archive lock and the archive
// slots.
func (s *SyncServer) transferStored(uuid string, epoch string) error {
	for epoch != "" {
		meta, state, err := s.store.LoadArchive(uuid, epoch)
		if err != nil {
			return err
		}
		doc, err := automerge.Load(state)
		if err != nil {
			return err
		}
		if epoch, err = s.transferArchive(uuid, meta, doc, nil); err != nil {
			return err
		}
	}
	return nil
}

// peekMarker returns the archive heads of the last transfer marker of an epoch in the document
// of the epoch that replaced it
func (s *SyncServer) peekMarker(uuid string, current *DocumentMeta, target string, epoch string) ([]automerge.ChangeHash, error) {
	if target != current.Epoch {
		meta, state, err := s.store.LoadArchive(uuid, target)
		if err != nil {
			return nil, err
		}
		doc, err := automerge.Load(state)
		if err != nil {
			return nil, err
		}
		_, heads, err := s.findMarker(doc, meta.TransferMarkers[epoch], epoch)
		return heads, err
	}
	d := s.treeManager.GetDocument(s.treeManager.IDOfRelPath(current.Path))
	if d == nil {
		return nil, fmt.Errorf("the document %s is not in the tree", current.Path)
	}
	var heads []automerge.ChangeHash
	err := s.withSession(d, func(ds *docSession) error {
		if ds.meta.UUID != uuid || ds.meta.Epoch != target {
			return fmt.Errorf("the document %s changed", current.Path)
		}
		var err error
		_, heads, err = s.findMarker(ds.doc, ds.meta.TransferMarkers[epoch], epoch)
		return err
	})
	return heads, err
}

// computeGroups returns the text changes of the archive since the marker heads, one per run of
// changes of one actor. newChanges are applied to doc on the way. The text is read once per
// group: per change it would take minutes on a large archive.
func computeGroups(doc *automerge.Doc, markerHeads []automerge.ChangeHash, newChanges []*automerge.Change) ([]transferGroup, error) {
	base, changes := doc, newChanges
	if !sameHeads(doc.Heads(), markerHeads) {
		// recovery: the archive is ahead of the marker, replay it from there
		if len(newChanges) > 0 {
			if err := doc.LoadIncremental(automerge.SaveChanges(newChanges)); err != nil {
				return nil, err
			}
		}
		var err error
		if base, err = doc.Fork(markerHeads...); err != nil {
			return nil, err
		}
		if changes, err = doc.Changes(markerHeads...); err != nil {
			return nil, err
		}
	}
	text, err := ContentText(base)
	if err != nil {
		return nil, err
	}
	var groups []transferGroup
	for i := 0; i < len(changes); {
		j := i + 1
		for j < len(changes) && changes[j].ActorID() == changes[i].ActorID() {
			j++
		}
		group := changes[i:j]
		if err = base.LoadIncremental(automerge.SaveChanges(group)); err != nil {
			return nil, err
		}
		after, err := ContentText(base)
		if err != nil {
			return nil, err
		}
		if after != text {
			at := group[0].Timestamp()
			for _, ch := range group {
				if ch.Timestamp().After(at) {
					at = ch.Timestamp()
				}
			}
			groups = append(groups, transferGroup{actor: group[0].ActorID(), at: at, before: text, after: after})
			text = after
		}
		i = j
	}
	return groups, nil
}

// applyTransfer forks doc at the marker and applies the groups as changes, then a new marker.
// actorFor returns the actor to write a group's changes with.
func (s *SyncServer) applyTransfer(doc *automerge.Doc, marker automerge.ChangeHash, groups []transferGroup, epoch string,
	archiveHeads []automerge.ChangeHash, actorFor func(actor string) (string, error)) (*automerge.Doc, automerge.ChangeHash, error) {
	var none automerge.ChangeHash
	fork, err := doc.Fork(marker)
	if err != nil {
		return nil, none, err
	}
	for _, g := range groups {
		actor, err := actorFor(g.actor)
		if err != nil {
			return nil, none, err
		}
		if err = fork.SetActorID(actor); err != nil {
			return nil, none, err
		}
		current, err := ContentText(fork)
		if err != nil {
			return nil, none, err
		}
		if current != g.before {
			return nil, none, errors.New("the text at the transfer marker differs from the archive")
		}
		if err = SpliceDiff(fork.Path(ContentKey).Text(), g.before, g.after); err != nil {
			return nil, none, err
		}
		at := g.at
		if _, err = fork.Commit("changes of epoch "+epoch, automerge.CommitOptions{Time: &at}); err != nil {
			return nil, none, err
		}
	}
	if err = s.commitMarker(fork, epoch, archiveHeads, time.Now()); err != nil {
		return nil, none, err
	}
	return fork, fork.Heads()[0], nil
}

// actorsSince returns the actors of the changes of doc after heads
func actorsSince(doc *automerge.Doc, heads ...automerge.ChangeHash) (map[string]bool, error) {
	changes, err := doc.Changes(heads...)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, ch := range changes {
		out[ch.ActorID()] = true
	}
	return out, nil
}

// newActorFor creates a new actor of the subject of another actor, with the label of its app
// token if it has one
func (s *SyncServer) newActorFor(actor string) (string, error) {
	b, _ := s.actors.Binding(actor)
	if b.Subject == "" || strings.HasPrefix(b.Subject, ":") {
		return s.actors.NewServerActor(cmp.Or(b.Subject, ActorUserServer))
	}
	return s.actors.NewAgentActor(Agent{AccountID: b.Subject, TokenID: b.AppTokenID, TokenName: b.AppTokenName})
}

// transferActors returns the actor a transfer writes the changes of an actor with: the same,
// or one new actor per actor that already wrote after the marker (two writers with one actor
// would break the document), whose rename records follow it. announce is called once per
// actor.
func (s *SyncServer) transferActors(uuid string, relPath string, taken map[string]bool, announce func(actor string)) func(string) (string, error) {
	replaced := map[string]string{}
	return func(actor string) (string, error) {
		if r, ok := replaced[actor]; ok {
			return r, nil
		}
		use := actor
		if taken[actor] {
			fresh, err := s.newActorFor(actor)
			if err != nil {
				return "", err
			}
			log.Printf("The actor %s of a transfer into %s has changes after the marker, using %s", actor, relPath, fresh)
			if s.reservations != nil {
				s.reservations.CopyRenameActor(uuid, actor, fresh)
			}
			use = fresh
		}
		replaced[actor] = use
		announce(use)
		return use, nil
	}
}

// transferIntoLive applies the groups to the current document at the marker, merges them and
// flushes the document
func (s *SyncServer) transferIntoLive(uuid string, relPath string, target string, epoch string, markerHeads []automerge.ChangeHash,
	groups []transferGroup, archiveHeads []automerge.ChangeHash) error {
	d := s.treeManager.GetDocument(s.treeManager.IDOfRelPath(relPath))
	if d == nil {
		return fmt.Errorf("the document %s is not in the tree", relPath)
	}
	return s.withSession(d, func(ds *docSession) error {
		if ds.meta.UUID != uuid || ds.meta.Epoch != target {
			return fmt.Errorf("the document %s changed", relPath)
		}
		marker, heads, err := s.findMarker(ds.doc, ds.meta.TransferMarkers[epoch], epoch)
		if err != nil {
			return err
		}
		if !sameHeads(heads, markerHeads) {
			return errors.New("the transfer marker moved")
		}
		taken, err := actorsSince(ds.doc, marker)
		if err != nil {
			return err
		}
		actorFor := s.transferActors(uuid, relPath, taken, func(actor string) {
			ds.announceActorLocked(actor, s.actors.Owner(actor), nil)
		})
		fork, newMarker, err := s.applyTransfer(ds.doc, marker, groups, epoch, archiveHeads, actorFor)
		if err != nil {
			return err
		}
		changes, err := fork.Changes(marker)
		if err != nil {
			return err
		}
		if _, err = ds.doc.Merge(fork); err != nil {
			return err
		}
		if ds.meta.TransferMarkers == nil {
			ds.meta.TransferMarkers = map[string]string{}
		}
		ds.meta.TransferMarkers[epoch] = newMarker.String()
		ds.countChangesLocked(changes)
		ds.broadcastSyncLocked()
		ds.renameActorsChangedLocked(changes)
		ds.scheduleFlushLocked()
		ds.flushLocked()
		if ds.dirty {
			return errors.New("the document could not be saved")
		}
		log.Printf("Transferred %d changes of the archived epoch %s into %s", len(groups), epoch, relPath)
		return nil
	})
}

// transferIntoArchive applies the groups to an archived epoch that replaced the older one (a
// page compacted twice). Caller holds the archive lock and the archive slots.
func (s *SyncServer) transferIntoArchive(uuid string, target string, epoch string, markerHeads []automerge.ChangeHash,
	groups []transferGroup, archiveHeads []automerge.ChangeHash) error {
	meta, state, err := s.store.LoadArchive(uuid, target)
	if err != nil {
		return err
	}
	doc, err := automerge.Load(state)
	if err != nil {
		return err
	}
	marker, heads, err := s.findMarker(doc, meta.TransferMarkers[epoch], epoch)
	if err != nil {
		return err
	}
	if !sameHeads(heads, markerHeads) {
		return errors.New("the transfer marker moved")
	}
	taken, err := actorsSince(doc, marker)
	if err != nil {
		return err
	}
	actorFor := s.transferActors(uuid, meta.Path, taken, func(string) {})
	fork, newMarker, err := s.applyTransfer(doc, marker, groups, epoch, archiveHeads, actorFor)
	if err != nil {
		return err
	}
	if _, err = doc.Merge(fork); err != nil {
		return err
	}
	if meta.TransferMarkers == nil {
		meta.TransferMarkers = map[string]string{}
	}
	meta.TransferMarkers[epoch] = newMarker.String()
	meta.Heads, meta.Transferred = formatHeads(doc.Heads()), false
	return s.store.SaveArchive(meta, doc.Save())
}

// maintenanceLoop runs the maintenance of the archives at the start and then periodically
func (s *SyncServer) maintenanceLoop() {
	s.RunHistoryMaintenance()
	ticker := time.NewTicker(s.MaintenancePeriod)
	defer ticker.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-ticker.C:
			s.RunHistoryMaintenance()
		}
	}
}

// RunHistoryMaintenance transfers what archives have not transferred, deletes expired archives
// and queues the pages above the compaction threshold
func (s *SyncServer) RunHistoryMaintenance() {
	limits := s.historyLimits()
	archives, err := s.store.Archives()
	if err != nil {
		log.Printf("Unable to list the archived epochs: %v", err)
		return
	}
	for _, a := range archives {
		// after three failures in a row, at most once a day
		if !a.Meta.Transferred && (a.Meta.Failures < 3 || time.Since(a.Meta.LastFailure) >= 24*time.Hour) {
			s.retryTransfer(a.Meta)
		}
	}
	if archives, err = s.store.Archives(); err != nil {
		log.Printf("Unable to list the archived epochs: %v", err)
		return
	}
	for _, a := range archives {
		if limits.ArchiveRetention <= 0 || time.Since(a.Meta.ArchivedAt) < limits.ArchiveRetention || !a.Meta.Transferred {
			continue
		}
		if slices.ContainsFunc(archives, func(o ArchiveInfo) bool {
			return o.Meta.UUID == a.Meta.UUID && o.Meta.ReplacedBy == a.Meta.Epoch && !o.Meta.Transferred
		}) {
			continue
		}
		lock := s.archiveLock(a.Meta.UUID)
		if !lock.TryLock() {
			continue
		}
		// the listing is older than the lock: an upload may have changed the archives since
		if !s.archiveExpirable(a.Meta.UUID, a.Meta.Epoch) {
			lock.Unlock()
			continue
		}
		err = s.store.DeleteArchive(a.Meta.UUID, a.Meta.Epoch)
		lock.Unlock()
		if err != nil {
			log.Printf("Unable to delete the expired archive %s/%s: %v", a.Meta.UUID, a.Meta.Epoch, err)
			continue
		}
		metrics.DocumentArchivesExpired.Inc()
		s.logSyncEvent(SyncEvent{Kind: SyncEventArchiveExpired, Path: a.Meta.Path})
		log.Printf("Deleted the archive of the epoch %s of %s after %s", a.Meta.Epoch, a.Meta.Path, limits.ArchiveRetention)
	}
	if limits.CompactOperations > 0 {
		for _, meta := range s.store.Metas() {
			if meta.Operations >= limits.CompactOperations {
				s.queueCompaction(meta.UUID, time.Now())
			}
		}
	}
	s.refreshArchiveGauges()
}

// archiveExpirable reports whether an archive may be deleted: its changes are transferred, and
// no older archive still has to transfer into it. The caller holds the archive lock.
func (s *SyncServer) archiveExpirable(uuid string, epoch string) bool {
	meta := s.store.ArchiveMetaOf(uuid, epoch)
	if meta == nil || !meta.Transferred {
		return false
	}
	archives, err := s.store.Archives()
	if err != nil {
		log.Printf("Unable to list the archived epochs: %v", err)
		return false
	}
	return !slices.ContainsFunc(archives, func(o ArchiveInfo) bool {
		return o.Meta.UUID == uuid && o.Meta.ReplacedBy == epoch && !o.Meta.Transferred
	})
}

// retryTransfer transfers an archive whose changes are not transferred yet
func (s *SyncServer) retryTransfer(meta *ArchiveMeta) {
	lock := s.archiveLock(meta.UUID)
	if !lock.TryLock() {
		return
	}
	defer lock.Unlock()
	if !s.acquireArchiveSlots() {
		return
	}
	err := s.transferStored(meta.UUID, meta.Epoch)
	<-archiveLoad
	<-loadSlots
	if err == nil {
		metrics.DocumentArchiveTransfers.WithLabelValues(metrics.ResultOK).Inc()
		return
	}
	if errors.Is(err, errDocumentDeleted) {
		// it waits for a restore of the page, and does not expire meanwhile
		log.Printf("The archived epoch %s of %s waits for its page to be restored", meta.Epoch, meta.Path)
		return
	}
	metrics.DocumentArchiveTransfers.WithLabelValues(metrics.ResultError).Inc()
	log.Printf("Unable to transfer the archived epoch %s of %s: %v", meta.Epoch, meta.Path, err)
	if current := s.store.ArchiveMetaOf(meta.UUID, meta.Epoch); current != nil {
		current.Failures++
		current.LastFailure = time.Now().UTC()
		if err = s.store.SaveArchive(current, nil); err != nil {
			log.Printf("Unable to record the failed transfer of %s/%s: %v", meta.UUID, meta.Epoch, err)
		}
	}
}

// refreshArchiveGauges sets the gauges of the archives
func (s *SyncServer) refreshArchiveGauges() {
	archives, err := s.store.Archives()
	if err != nil {
		log.Printf("Unable to list the archived epochs: %v", err)
		return
	}
	var size int64
	untransferred := 0
	for _, a := range archives {
		size += a.Bytes
		if !a.Meta.Transferred {
			untransferred++
		}
	}
	metrics.DocumentOperationsMax.Set(float64(s.store.MaxOperations()))
	metrics.DocumentArchives.Set(float64(len(archives)))
	metrics.DocumentArchiveBytes.Set(float64(size))
	metrics.DocumentArchivesUntransferred.Set(float64(untransferred))
}
