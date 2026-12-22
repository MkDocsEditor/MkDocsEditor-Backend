// Package collab is the realtime editing of documents: the Automerge sync over websockets,
// presence, the state of loaded documents, authorship and moves. See docs/sync-protocol.md.
package collab

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/activity"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/auth"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/itemids"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/metrics"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
	automerge "github.com/automerge/automerge-go"
	"github.com/gorilla/websocket"
)

// ErrDocumentInUse is returned when a document that clients are connected to should be deleted
var ErrDocumentInUse = errors.New("there are still clients connected to the document")

const (
	maxMessageSize = 64 << 20
	sendQueueSize  = 256

	// wsWriteTimeout limits a single websocket write
	wsWriteTimeout = 10 * time.Second
	// wsCloseTimeout is how long a closing connection may send its queued messages and how long
	// the client may take to answer the close frame
	wsCloseTimeout = 2 * time.Second
)

// SyncServer serves the document websocket: Automerge sync, presence and the persistence of
// the documents. See docs/sync-protocol.md.
type SyncServer struct {
	treeManager   *wiki.TreeManager
	store         *StateStore
	actors        *ActorRegistry
	authenticator *auth.Service
	upgrader      websocket.Upgrader

	// timings, can be shortened in tests
	FlushDelay       time.Duration
	HeartbeatPeriod  time.Duration
	HeartbeatTimeout time.Duration
	// GhostLifetime is how long the cursor of a user stays after they left
	GhostLifetime time.Duration
	// AgentPresenceLifetime is how long an agent without a focus stays present after its last change
	AgentPresenceLifetime time.Duration
	// AgentFocusLifetime is how long an agent with a focus stays present after its last change
	// or focus
	AgentFocusLifetime time.Duration
	HelloTimeout       time.Duration
	// CompactionDelay is how long a page with a large history waits before it is compacted,
	// MaintenancePeriod how often archives expire
	CompactionDelay   time.Duration
	MaintenancePeriod time.Duration
	// ArchiveUploadTimeout limits the exchange with a client of an archived epoch
	ArchiveUploadTimeout time.Duration

	// history is the compaction of large histories and the archives, see history.go
	history historyState

	// OnFileWritten is called (with the session lock held) after the server wrote a document file
	OnFileWritten func(relPath string)

	// changeRecorder is told which users changed which document (the git committer)
	changeRecorder ChangeRecorder
	// activity holds the pins and the feed of the dashboard
	activity *activity.Store

	// eventLog receives the sync events, nil if they are not logged. See SetEventLog.
	eventLog *log.Logger

	// reservations are the paths of files on their way to the server, nil without them. See
	// SetReservations.
	reservations Reservations
	// renames are the pages the rename worker has to look at; renamesDone is closed when it
	// stopped
	renames renameQueue
	// afterMoveRename runs in a move after the rename, see SetAfterMoveRename; duringMoveUndo
	// in the undo of a failed move, see SetDuringMoveUndo. Guarded by mu.
	afterMoveRename func()
	duringMoveUndo  func()
	// startupMoves are the interrupted moves the first build applied, finished by
	// SetReservations
	startupMoves []itemids.Move
	renamesDone  chan struct{}

	mu sync.Mutex
	// loaded documents by path relative to the docs folder
	sessions map[string]*docSession
	closed   bool

	clientCounter atomic.Uint64
	// heavy limits the rate of large sync messages of each user
	heavy       heavyLimiters
	treeChanges chan struct{}
	stop        chan struct{}
	workerDone  chan struct{}

	// events websocket
	eventsMu     sync.Mutex
	eventConns   map[*wsConn]struct{}
	eventsClosed bool
	treeEvents   chan struct{}
	// accessRequests wakes the events worker when the pending access requests changed
	accessRequests chan struct{}
	// lastPending is the number of pending access requests admins know. Guarded by eventsMu.
	lastPending   int
	onlineChanges chan struct{}
	// feedChanges wakes the events worker when the feed changed
	feedChanges chan struct{}
	// reservationChanges wakes the events worker when the reservations changed
	reservationChanges chan struct{}
	eventsDone         chan struct{}

	// authorshipMu guards the running authorship jobs by document uuid. It is taken while
	// holding a session lock, never the other way round.
	authorshipMu      sync.Mutex
	authorshipJobs    map[string]*authorshipJob
	authorshipStopped bool
	authorshipWorkers sync.WaitGroup
	authorshipSlots   chan struct{}
}

// NewSyncServer creates the sync server. stateDir holds the Automerge state.
func NewSyncServer(treeManager *wiki.TreeManager, authenticator *auth.Service, stateDir string, allowedOrigins []string) (*SyncServer, error) {
	if err := CheckStateDir(stateDir, treeManager.RootPath()); err != nil {
		return nil, err
	}
	store, err := NewStateStore(stateDir)
	if err != nil {
		return nil, err
	}
	actors, err := NewActorRegistry(authenticator)
	if err != nil {
		return nil, err
	}
	activityStore, err := activity.Open(stateDir)
	if err != nil {
		return nil, err
	}
	s := &SyncServer{
		treeManager:   treeManager,
		store:         store,
		actors:        actors,
		activity:      activityStore,
		authenticator: authenticator,
		upgrader: websocket.Upgrader{
			ReadBufferSize:  4096,
			WriteBufferSize: 4096,
			CheckOrigin:     checkOrigin(allowedOrigins),
		},
		authorshipJobs:        map[string]*authorshipJob{},
		authorshipSlots:       make(chan struct{}, authorshipParallelJobs),
		FlushDelay:            2 * time.Second,
		HeartbeatPeriod:       5 * time.Second,
		HeartbeatTimeout:      15 * time.Second,
		GhostLifetime:         defaultGhostLifetime,
		AgentPresenceLifetime: defaultAgentPresenceLifetime,
		AgentFocusLifetime:    defaultAgentFocusLifetime,
		HelloTimeout:          10 * time.Second,
		CompactionDelay:       defaultCompactionDelay,
		MaintenancePeriod:     defaultMaintenancePeriod,
		ArchiveUploadTimeout:  archiveUploadTimeout,
		sessions:              map[string]*docSession{},
		treeChanges:           make(chan struct{}, 1),
		stop:                  make(chan struct{}),
		workerDone:            make(chan struct{}),
		eventConns:            map[*wsConn]struct{}{},
		treeEvents:            make(chan struct{}, 1),
		accessRequests:        make(chan struct{}, 1),
		lastPending:           -1,
		onlineChanges:         make(chan struct{}, 1),
		feedChanges:           make(chan struct{}, 1),
		reservationChanges:    make(chan struct{}, 1),
		renames:               newRenameQueue(),
		renamesDone:           make(chan struct{}),
		eventsDone:            make(chan struct{}),
	}
	treeManager.AddTreeChangeListener(func(_, _ *wiki.Section) {
		metrics.TreeRebuilds.Inc()
		select {
		case s.treeChanges <- struct{}{}:
		default:
		}
		select {
		case s.treeEvents <- struct{}{}:
		default:
		}
	})
	s.lineUpStates()
	s.startupMoves = treeManager.Registry().StartupMoves()
	activityStore.OnFeedChanged(s.feedChanged)
	go s.treeWorker()
	go s.eventsWorker()
	go s.renameWorker()
	authenticator.OnRevoke(s.onRevoke)
	authenticator.OnAccessRequestsChanged(s.accessRequestsChanged)
	return s, nil
}

// onRevoke closes the websockets of ended sessions, disabled accounts and changed roles
func (s *SyncServer) onRevoke(e auth.RevokeEvent) {
	match := func(c *wsConn) bool {
		if e.Reason == auth.RevokeKiosk {
			// the user of a kiosk session changed: the account of the connection is the acting user
			return c.sessionID == e.SessionID
		}
		if c.user == nil || c.user.ID != e.AccountID {
			return false
		}
		switch {
		case e.SessionID != "":
			return c.sessionID == e.SessionID
		case e.ExceptSessionID != "":
			return c.sessionID != e.ExceptSessionID
		}
		return true
	}
	code, reason := CloseUnauthorized, "session ended"
	switch e.Reason {
	case auth.RevokeDisabled:
		reason = "account disabled"
	case auth.RevokeRole:
		code, reason = CloseForbidden, "role changed"
	case auth.RevokeKiosk:
		reason = "the kiosk user changed"
	}
	var conns []*wsConn
	s.mu.Lock()
	for _, session := range s.sessions {
		session.mu.Lock()
		for c := range session.conns {
			if match(c) {
				conns = append(conns, c)
			}
		}
		session.mu.Unlock()
	}
	s.mu.Unlock()
	s.eventsMu.Lock()
	for c := range s.eventConns {
		if match(c) {
			conns = append(conns, c)
		}
	}
	s.eventsMu.Unlock()
	for _, c := range conns {
		c.fail(code, ErrCodeUnauthorized, reason)
	}
}

// checkOrigin allows websocket upgrades from the configured CORS origins and from clients
// that send no Origin header (native apps). Without configured origins every origin is allowed.
func checkOrigin(allowedOrigins []string) func(r *http.Request) bool {
	return func(r *http.Request) bool {
		origin := r.Header.Get("Origin")
		if origin == "" || len(allowedOrigins) == 0 {
			return true
		}
		for _, allowed := range allowedOrigins {
			if allowed == "*" || strings.EqualFold(strings.TrimRight(allowed, "/"), origin) {
				return true
			}
		}
		return false
	}
}

func (s *SyncServer) relPath(absPath string) (string, error) {
	rel, err := filepath.Rel(s.treeManager.RootPath(), absPath)
	if err != nil {
		return "", err
	}
	if !filepath.IsLocal(rel) {
		return "", fmt.Errorf("%s is outside the docs folder", absPath)
	}
	return filepath.ToSlash(rel), nil
}

// ChangeRecorder is told about the changes users make to documents. RecordChanges is called with
// the session lock held, so it must not block or call back into the sync server.
type ChangeRecorder interface {
	RecordChanges(relPath string, countsByUser map[string]int)
	// RecordAgent notes that an account changed the document with the named app token
	RecordAgent(relPath string, accountID string, tokenName string)
	// RecordAgentEdit notes that an account changed the document with the named app token
	// from before to after, so the edit can get a commit of its own
	RecordAgentEdit(relPath string, accountID string, tokenName string, before string, after string)
}

// SetChangeRecorder sets the recorder of user changes. Call it before serving requests.
func (s *SyncServer) SetChangeRecorder(r ChangeRecorder) {
	s.changeRecorder = r
}

// FlushPath writes a loaded document (path relative to the docs folder) to disk now
func (s *SyncServer) FlushPath(relPath string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if session := s.sessions[relPath]; session != nil {
		session.mu.Lock()
		if !session.closed {
			session.flushLocked()
		}
		session.mu.Unlock()
	}
}

// FlushAll writes all loaded documents to disk now
func (s *SyncServer) FlushAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, session := range s.sessions {
		session.mu.Lock()
		if !session.closed {
			session.flushLocked()
		}
		session.mu.Unlock()
	}
}

// HasConnections reports whether clients are connected to a document (path relative to the docs folder)
func (s *SyncServer) HasConnections(relPath string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	session := s.sessions[relPath]
	if session == nil {
		return false
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	return len(session.conns) > 0
}

func (s *SyncServer) notifyWritten(relPath string) {
	if s.OnFileWritten != nil {
		s.OnFileWritten(relPath)
	}
}

// actorInfo describes the user of an actor. subject is an account id or a pseudo user.
func (s *SyncServer) actorInfo(actorID string, subject string) ActorInfo {
	info := ActorInfo{ActorID: actorID, Username: subject, DisplayName: subject, Color: "#868e96"}
	switch subject {
	case ActorUserDisk:
		info.DisplayName = "External change"
	case ActorUserServer:
		info.DisplayName = "Server"
	default:
		if u := s.authenticator.UserByID(subject); u != nil {
			info.AccountID = u.ID
			info.Username = u.Username
			info.DisplayName = u.DisplayName
			info.Color = u.Color
			info.Avatar = u.Avatar
		} else {
			info.Color = auth.ColorForUsername(subject)
		}
	}
	if b, ok := s.actors.Binding(actorID); ok && b.AppTokenID != "" {
		info.Agent = &AgentInfo{TokenID: b.AppTokenID, Name: b.AppTokenName}
	}
	return info
}

// currentUser returns the account of a connection as it is now. The user of a connection is
// the one of its login, so a later change of the name, colour or avatar is not in it.
func (s *SyncServer) currentUser(u *auth.User) *auth.User {
	if s.authenticator != nil {
		if current := s.authenticator.UserByID(u.ID); current != nil {
			return current
		}
	}
	return u
}

// AccountChanged tells the clients about a changed profile (name, colour, avatar): every open
// document gets the presence of each connection of the account and its actors again, and the
// events connections a new online list.
func (s *SyncServer) AccountChanged(accountID string) {
	actorIDs := []string{}
	for id, binding := range s.actors.All() {
		if binding.Subject == accountID {
			actorIDs = append(actorIDs, id)
		}
	}
	sort.Strings(actorIDs)
	s.mu.Lock()
	sessions := make([]*docSession, 0, len(s.sessions))
	for _, session := range s.sessions {
		sessions = append(sessions, session)
	}
	s.mu.Unlock()
	for _, session := range sessions {
		session.mu.Lock()
		if !session.closed {
			for _, id := range actorIDs {
				session.announceActorLocked(id, accountID, nil)
			}
			for c := range session.conns {
				if c.user.ID == accountID {
					session.broadcastLocked(c.presenceLocked(), c)
				}
			}
		}
		session.mu.Unlock()
	}
	s.onlineChanged()
}

// subjectUsername returns the current username of a subject (account id or pseudo user)
func (s *SyncServer) subjectUsername(subject string) (username string, accountID string) {
	if strings.HasPrefix(subject, ":") || subject == "" {
		return subject, ""
	}
	if u := s.authenticator.UserByID(subject); u != nil {
		return u.Username, u.ID
	}
	return subject, ""
}

// Actors returns the actor map
func (s *SyncServer) Actors() []ActorInfo {
	all := s.actors.All()
	out := make([]ActorInfo, 0, len(all))
	for _, id := range SortedActorIDs(all) {
		out = append(out, s.actorInfo(id, all[id].Subject))
	}
	return out
}

// CurrentText returns the live text of a loaded document. ok is false if it is not loaded.
func (s *SyncServer) CurrentText(d *wiki.Document) (string, bool) {
	rel, err := s.relPath(d.Path)
	if err != nil {
		return "", false
	}
	s.mu.Lock()
	session := s.sessions[rel]
	s.mu.Unlock()
	if session == nil {
		return "", false
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.closed {
		return "", false
	}
	text, err := session.text()
	return text, err == nil
}

// IsClientConnected reports whether clients are connected to the document at absPath or below it
func (s *SyncServer) IsClientConnected(absPath string) bool {
	rel, err := s.relPath(absPath)
	if err != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for p, session := range s.sessions {
		if rel == "." || wiki.IsInside(p, rel) {
			session.mu.Lock()
			n := len(session.conns)
			session.mu.Unlock()
			if n > 0 {
				return true
			}
		}
	}
	return false
}

// DeleteItem runs the deletion of the file or folder at absPath. Without force it refuses with
// ErrDocumentInUse while clients are connected to an affected document.
func (s *SyncServer) DeleteItem(absPath string, force bool, remove func() error) error {
	rel, err := s.relPath(absPath)
	if err != nil {
		return err
	}
	if !force && s.IsClientConnected(absPath) {
		return ErrDocumentInUse
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	affected := map[string]*docSession{}
	for p, session := range s.sessions {
		if wiki.IsInside(p, rel) {
			affected[p] = session
			session.mu.Lock()
			session.flushLocked()
			session.mu.Unlock()
		}
	}
	if err = remove(); err != nil {
		return err
	}
	for p, session := range affected {
		s.closeDeletedLocked(p, session)
	}
	if err = s.store.Archive(rel); err != nil {
		log.Printf("Unable to archive the state of %s: %v", rel, err)
	}
	return nil
}

// closeDeletedLocked tells the clients of a deleted document and unloads it. Caller holds s.mu.
func (s *SyncServer) closeDeletedLocked(p string, session *docSession) {
	session.mu.Lock()
	for c := range session.conns {
		c.send(&MessageBase{Type: MsgDocumentDeleted, DocumentID: session.docID})
		c.close(CloseNotFound, "document deleted")
	}
	session.closed = true
	s.logSyncEvent(SyncEvent{Kind: SyncEventDeleted, Path: session.meta.Path, Connections: len(session.conns)})
	if session.flushTimer != nil {
		session.flushTimer.Stop()
	}
	session.mu.Unlock()
	delete(s.sessions, p)
}

// treeWorker reacts to tree rebuilds (file watcher, REST changes): it merges external changes of
// loaded documents and handles documents deleted on disk.
func (s *SyncServer) treeWorker() {
	defer close(s.workerDone)
	for {
		select {
		case <-s.stop:
			return
		case <-s.treeChanges:
			s.CheckDisk()
		}
	}
}

// CheckDisk compares every loaded document with its file
func (s *SyncServer) CheckDisk() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for p, session := range s.sessions {
		session.mu.Lock()
		if session.closed {
			session.mu.Unlock()
			continue
		}
		exists, err := session.checkDiskLocked()
		session.mu.Unlock()
		if err != nil {
			log.Printf("Unable to check %s for external changes: %v", p, err)
		}
		if !exists {
			log.Printf("Document %s was deleted on disk", p)
			s.closeDeletedLocked(p, session)
			if err = s.store.Archive(p); err != nil {
				log.Printf("Unable to archive the state of %s: %v", p, err)
			}
		}
	}
}

// Close flushes all documents and disconnects all clients
func (s *SyncServer) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.authorshipMu.Lock()
	s.authorshipStopped = true
	s.authorshipMu.Unlock()
	for p, session := range s.sessions {
		session.mu.Lock()
		session.flushLocked()
		session.closed = true
		for c := range session.conns {
			c.close(CloseGoingAway, "server shutting down")
		}
		session.mu.Unlock()
		delete(s.sessions, p)
	}
	s.mu.Unlock()
	close(s.stop)
	s.stopHistory()
	s.authorshipWorkers.Wait()
	<-s.workerDone
	<-s.eventsDone
	<-s.renamesDone
	if err := s.activity.Close(); err != nil {
		log.Printf("Unable to close the activity database: %v", err)
	}
}

// Activity returns the store of the pins and the feed
func (s *SyncServer) Activity() *activity.Store {
	return s.activity
}

// HandleWebsocket serves GET /document/{id}/ws/. user and sessionID are those of the upgrade
// request if it was authenticated: else the hello message has to bring a ticket. It returns
// wiki.ErrNotFound for an unknown document, before the upgrade.
func (s *SyncServer) HandleWebsocket(w http.ResponseWriter, r *http.Request, user *auth.User, sessionID string, documentID string) error {
	if s.treeManager.GetDocument(documentID) == nil {
		return wiki.ErrNotFound
	}
	ws, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		// the upgrader already wrote an error response
		return nil
	}
	ws.SetReadLimit(maxMessageSize)
	metrics.WebsocketConnections.WithLabelValues(metrics.ConnectionDocument).Inc()

	conn := newWsConn(s, ws, user, sessionID)
	go conn.writeLoop()
	conn.run(documentID)
	return nil
}

// join adds an authenticated connection to the session of its document, loading it if needed
func (s *SyncServer) join(conn *wsConn, d *wiki.Document) (*docSession, error) {
	rel, err := s.relPath(d.Path)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, errors.New("server is shutting down")
	}
	session := s.sessions[rel]
	if session == nil {
		session, err = s.loadSession(rel, d.Path, d.ID)
		if err != nil {
			return nil, err
		}
		s.sessions[rel] = session
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if err = conn.attachLocked(session); err != nil {
		return nil, err
	}
	s.logSyncEvent(SyncEvent{
		Kind: SyncEventJoined, Path: session.meta.Path, User: conn.user.Username, ClientID: conn.clientID,
		Client: conn.clientName, Access: conn.access(), Connections: len(session.conns),
	})
	s.onlineChanged()
	return session, nil
}

// withSession runs f with the session of a document, holding its lock. A document that is not
// loaded is loaded for the call and unloaded again afterwards.
func (s *SyncServer) withSession(d *wiki.Document, f func(session *docSession) error) error {
	rel, err := s.relPath(d.Path)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("server is shutting down")
	}
	session := s.sessions[rel]
	temporary := session == nil
	if temporary {
		session, err = s.loadSession(rel, d.Path, d.ID)
		if err != nil {
			return err
		}
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	err = f(session)
	if temporary {
		session.flushLocked()
		if session.dirty {
			// keep it loaded until the flush succeeds
			s.sessions[rel] = session
			session.scheduleFlushLocked()
		} else {
			session.snapshotAuthorshipLocked()
			session.closed = true
			s.noteUnloaded(session.meta)
		}
	}
	return err
}

// leave removes a connection and unloads the document when it was the last one
func (s *SyncServer) leave(conn *wsConn) {
	session := conn.session
	if session == nil {
		return
	}
	session.mu.Lock()
	if _, ok := session.conns[conn]; !ok {
		session.mu.Unlock()
		return
	}
	delete(session.conns, conn)
	leave := session.instanceLeftLocked(conn, time.Now())
	session.savePositionsLocked()
	s.logSyncEvent(SyncEvent{
		Kind: SyncEventLeft, Path: session.meta.Path, User: conn.user.Username, ClientID: conn.clientID,
		Client: conn.clientName, Access: conn.access(), Connections: len(session.conns),
	})
	s.onlineChanged()
	session.broadcastLocked(leave, nil)
	remaining := len(session.conns)
	session.mu.Unlock()
	if remaining > 0 {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	session.mu.Lock()
	defer session.mu.Unlock()
	if len(session.conns) > 0 || session.closed {
		return
	}
	session.flushLocked()
	if session.dirty {
		// keep it loaded so nothing is lost; the next flush retries
		session.scheduleFlushLocked()
		return
	}
	session.snapshotAuthorshipLocked()
	session.closed = true
	if s.sessions[session.meta.Path] == session {
		delete(s.sessions, session.meta.Path)
	}
	s.logSyncEvent(SyncEvent{Kind: SyncEventUnloaded, Path: session.meta.Path})
	s.noteUnloaded(session.meta)
}

// wsConn is one websocket connection to a document
type wsConn struct {
	server   *SyncServer
	ws       *websocket.Conn
	user     *auth.User
	clientID string
	// clientName is the name the client sent in its hello message, shortened for the log
	clientName string
	// sessionID is the session the connection authenticated with, if any. user and
	// sessionID are set before the connection is added to a session or the events list.
	sessionID string
	// lastActive is the time of the last presence message, or of the connect. Guarded by
	// session.mu once the connection is in a session.
	lastActive time.Time

	outgoing   chan outgoingMessage
	closeOnce  sync.Once
	done       chan struct{}
	writerDone chan struct{}

	// guarded by session.mu
	session    *docSession
	actorID    string
	syncState  *automerge.SyncState
	shadow     *automerge.Doc
	selections json.RawMessage
	viewport   json.RawMessage
	// at is the position as indexes from the last presence, nil without; never relayed, see
	// viewerpositions.go
	at       *PresenceIndexes
	warnedRO bool
	// waiting counts the changes of this connection that wait for missing dependencies, in the
	// document or in the reader's shadow
	waiting depQueue
	// instanceID identifies the client instance, see resolveInstanceLocked. deviceName is what
	// others see as its device, instanceColor is a color that client chose for this instance.
	instanceID    string
	deviceName    string
	instanceColor string
	// ownSelections and ownViewport are the last non-empty ones, for the ghost of this
	// connection. Unlike LastPosition, other connections of the account do not overwrite them.
	ownSelections json.RawMessage
	ownViewport   json.RawMessage
	// baseHeads go into initial-content after the changes of an archived epoch were merged,
	// see mergeArchived. Set before the connection joins its session.
	baseHeads []string
	// helloEpoch is the epoch of the client's copy, "" without one. rebased is true when it is
	// another than that of the document and its changes were not merged through an archive: the
	// client applies its unsent text with a new actor.
	helloEpoch string
	rebased    bool
}

type outgoingMessage struct {
	data      []byte
	closeCode int
	reason    string
}

func newWsConn(s *SyncServer, ws *websocket.Conn, user *auth.User, sessionID string) *wsConn {
	return &wsConn{
		server:     s,
		ws:         ws,
		user:       user,
		sessionID:  sessionID,
		clientID:   fmt.Sprintf("c-%d", s.clientCounter.Add(1)),
		outgoing:   make(chan outgoingMessage, sendQueueSize),
		done:       make(chan struct{}),
		writerDone: make(chan struct{}),
		lastActive: time.Now(),
	}
}

// send queues a message. A client that does not keep up is disconnected.
func (c *wsConn) send(msg any) {
	data, err := json.Marshal(msg)
	if err != nil {
		log.Printf("Unable to encode websocket message: %v", err)
		return
	}
	select {
	case <-c.done:
	case c.outgoing <- outgoingMessage{data: data}:
	default:
		log.Printf("%s: send queue full, disconnecting", c.clientID)
		metrics.WebsocketSendQueueFull.Inc()
		c.terminate()
	}
}

// close sends a close frame after the queued messages
func (c *wsConn) close(code int, reason string) {
	select {
	case <-c.done:
	case c.outgoing <- outgoingMessage{closeCode: code, reason: reason}:
	default:
		c.terminate()
	}
}

func (c *wsConn) terminate() {
	c.closeOnce.Do(func() {
		close(c.done)
		_ = c.ws.Close()
	})
}

func (c *wsConn) writeLoop() {
	defer close(c.writerDone)
	ticker := time.NewTicker(c.server.HeartbeatPeriod)
	defer ticker.Stop()
	heartbeat, _ := json.Marshal(&MessageBase{Type: MsgHeartbeat})
	lastWrite := time.Now()
	for {
		select {
		case <-c.done:
			return
		case m := <-c.outgoing:
			_ = c.ws.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
			if m.closeCode != 0 {
				_ = c.ws.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(m.closeCode, m.reason))
				// give the client a moment to answer the close frame, then drop the connection
				time.AfterFunc(wsCloseTimeout, c.terminate)
				return
			}
			if err := c.ws.WriteMessage(websocket.TextMessage, m.data); err != nil {
				c.terminate()
				return
			}
			lastWrite = time.Now()
		case <-ticker.C:
			if time.Since(lastWrite) >= c.server.HeartbeatPeriod-10*time.Millisecond {
				_ = c.ws.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
				if err := c.ws.WriteMessage(websocket.TextMessage, heartbeat); err != nil {
					c.terminate()
					return
				}
				lastWrite = time.Now()
			}
		}
	}
}

func (c *wsConn) sendError(code string, message string) {
	c.send(&ErrorMessage{Type: MsgError, Code: code, Message: message})
}

func (c *wsConn) fail(closeCode int, errCode string, message string) {
	c.sendError(errCode, message)
	c.close(closeCode, message)
}

// shutdown lets the writer send the queued messages and a close frame, then drops the connection
func (c *wsConn) shutdown() {
	c.close(CloseNormal, "")
	select {
	case <-c.writerDone:
	case <-time.After(wsCloseTimeout):
	}
	c.terminate()
}

// readHello reads the first message of a connection. On failure it answers the client and
// returns nil.
func (c *wsConn) readHello() *HelloMessage {
	_ = c.ws.SetReadDeadline(time.Now().Add(c.server.HelloTimeout))
	_, data, err := c.ws.ReadMessage()
	if err != nil {
		if c.user == nil {
			c.close(CloseUnauthorized, "no hello received")
		}
		return nil
	}
	var hello HelloMessage
	if err = json.Unmarshal(data, &hello); err != nil || hello.Type != MsgHello {
		c.fail(CloseProtocolError, ErrCodeBadRequest, "the first message must be hello")
		return nil
	}
	return &hello
}

// authenticate redeems the ticket of a hello message, unless the upgrade request was
// authenticated already. It returns false after answering the client.
func (c *wsConn) authenticate(hello *HelloMessage) bool {
	if c.user != nil {
		return true
	}
	if hello.Ticket == "" {
		c.fail(CloseUnauthorized, ErrCodeUnauthorized, "authentication required")
		return false
	}
	user, sessionID, err := c.server.authenticator.RedeemTicket(hello.Ticket)
	if err != nil {
		c.fail(CloseUnauthorized, ErrCodeUnauthorized, err.Error())
		return false
	}
	c.user, c.sessionID = user, sessionID
	return true
}

// readMessage reads the next message within the heartbeat timeout. It returns false when the
// connection ended.
func (c *wsConn) readMessage() ([]byte, bool) {
	_ = c.ws.SetReadDeadline(time.Now().Add(c.server.HeartbeatTimeout))
	_, data, err := c.ws.ReadMessage()
	if err != nil {
		var netErr interface{ Timeout() bool }
		if errors.As(err, &netErr) && netErr.Timeout() {
			metrics.WebsocketHeartbeatTimeouts.Inc()
			c.close(CloseHeartbeatTimout, "heartbeat timeout")
		}
		return nil, false
	}
	return data, true
}

// failActor answers an actor id that was refused by the actor registry
func (c *wsConn) failActor(err error, foreignMessage string) {
	if errors.Is(err, ErrForeignActor) {
		c.fail(CloseForbidden, ErrCodeForeignActor, foreignMessage)
	} else {
		c.fail(CloseProtocolError, ErrCodeBadRequest, err.Error())
	}
}

// run handles the connection until it closes
func (c *wsConn) run(documentID string) {
	defer func() {
		c.server.leave(c)
		c.shutdown()
	}()

	hello := c.readHello()
	if hello == nil {
		return
	}
	if hello.DocumentID != "" && hello.DocumentID != documentID {
		c.fail(CloseProtocolError, ErrCodeBadRequest, "documentId does not match the URL")
		return
	}
	if !c.authenticate(hello) {
		return
	}
	if _, err := c.server.actors.Bind(hello.ActorID, c.user.ID); err != nil {
		c.failActor(err, err.Error())
		return
	}
	c.actorID = hello.ActorID
	c.clientName = shortClientName(hello.Client)
	if !validInstanceID(hello.InstanceID) {
		c.fail(CloseProtocolError, ErrCodeBadRequest, "instanceId must be 32 lowercase hex characters")
		return
	}
	if !validInstanceColor(hello.InstanceColor) {
		c.fail(CloseProtocolError, ErrCodeBadRequest, "instanceColor must be #rrggbb")
		return
	}
	c.instanceID, c.instanceColor = hello.InstanceID, hello.InstanceColor
	c.deviceName = c.resolveDeviceName()

	if c.openDocument(documentID, hello) {
		c.readLoop()
	}
}

// resolveDeviceName returns the name of the auth session, or else the client name of the hello
func (c *wsConn) resolveDeviceName() string {
	if c.sessionID != "" {
		if sess, err := c.server.authenticator.SessionByID(c.sessionID); err == nil && sess.DeviceName != "" {
			return shortClientName(sess.DeviceName)
		}
	}
	return c.clientName
}

// openDocument joins the session of the document. It returns false if the connection must close.
func (c *wsConn) openDocument(documentID string, hello *HelloMessage) bool {
	d := c.server.treeManager.GetDocument(documentID)
	if d == nil {
		c.send(&MessageBase{Type: MsgDocumentDeleted, DocumentID: documentID})
		c.close(CloseNotFound, "document not found")
		return false
	}
	// a client of an epoch a compaction replaced uploads its changes first; readers and
	// clients without the feature take the coarse path
	if hello.Epoch != "" && c.user.CanWrite() && slices.Contains(hello.Features, FeatureArchivedEpoch) {
		if uuid, ok := c.server.archivedEpochOf(d, hello.Epoch); ok {
			heads, ok := c.mergeArchived(documentID, uuid, hello.Epoch)
			if !ok {
				return false
			}
			c.baseHeads = heads
		}
	}
	c.helloEpoch = hello.Epoch
	if _, err := c.server.join(c, d); err != nil {
		log.Printf("%s: unable to open %s: %v", c.clientID, d.Path, err)
		if errors.Is(err, ErrNotUTF8) {
			c.fail(CloseNotFound, ErrCodeBadRequest, err.Error())
		} else {
			c.fail(CloseInternalError, ErrCodeInternal, "unable to open the document")
		}
		return false
	}
	log.Printf("%s: %s (%s) opened %s", c.clientID, c.user.Username, hello.Client, d.Path)
	return true
}

// readLoop handles the messages of a joined connection
func (c *wsConn) readLoop() {
	for {
		data, ok := c.readMessage()
		if !ok || !c.handleMessage(data) {
			return
		}
	}
}

// handleMessage handles one message. It returns false if the connection must close.
func (c *wsConn) handleMessage(data []byte) bool {
	var base MessageBase
	if err := json.Unmarshal(data, &base); err != nil {
		c.fail(CloseProtocolError, ErrCodeBadRequest, "invalid JSON")
		return false
	}
	switch base.Type {
	case MsgSyncRequest:
		var m SyncMessage
		if err := json.Unmarshal(data, &m); err != nil {
			c.fail(CloseProtocolError, ErrCodeBadRequest, "invalid sync-request")
			return false
		}
		return c.handleSync(m)
	case MsgPresence:
		var m PresenceMessage
		if err := json.Unmarshal(data, &m); err != nil || !validSelections(m.Selections) {
			c.sendError(ErrCodeBadRequest, "invalid presence")
			return true
		}
		view, ok := cleanViewport(m.Viewport)
		if !ok {
			c.sendError(ErrCodeBadRequest, "invalid presence")
			return true
		}
		color, ok := parseInstanceColor(data)
		if !ok {
			c.sendError(ErrCodeBadRequest, "invalid presence")
			return true
		}
		c.handlePresence(m.Selections, view, color, parsePresenceIndexes(data))
	}
	// heartbeats only keep the connection alive, unknown types are ignored for forward compatibility
	return true
}

// attachLocked registers the connection with the session and sends the initial messages.
// Caller holds session.mu.
func (c *wsConn) attachLocked(session *docSession) error {
	c.session = session
	c.rebased = c.helloEpoch != "" && c.helloEpoch != session.meta.Epoch && c.baseHeads == nil
	text, err := session.text()
	if err != nil {
		return err
	}
	syncDoc := session.doc
	readOnly := !c.user.CanWrite()
	if readOnly {
		c.shadow, err = session.doc.Fork()
		if err != nil {
			return err
		}
		syncDoc = c.shadow
	}
	c.syncState = automerge.NewSyncState(syncDoc)
	c.selections = json.RawMessage("[]")
	now := time.Now()
	session.resolveInstanceLocked(c, now)

	c.send(&InitialContentMessage{
		Type:          MsgInitialContent,
		DocumentID:    session.docID,
		Epoch:         session.meta.Epoch,
		UUID:          session.meta.UUID,
		DocumentState: encodeBase64(session.doc.Save()),
		Content:       text,
		ReadOnly:      readOnly,
		You:           c.userInfo(),
		Actors:        c.server.Actors(),
		BaseHeads:     c.baseHeads,
	})
	c.baseHeads = nil
	peers := make([]PresenceMessage, 0, len(session.conns))
	for other := range session.conns {
		peers = append(peers, other.presenceLocked())
	}
	peers = append(peers, session.agentPeersLocked()...)
	c.send(&PresenceSnapshotMessage{Type: MsgPresenceSnapshot, DocumentID: session.docID, Peers: peers, LastPositions: session.lastPositionsLocked(), Ghosts: session.ghostsLocked(now)})
	session.conns[c] = struct{}{}
	session.announceActorLocked(c.actorID, c.user.ID, c)
	session.broadcastLocked(c.presenceLocked(), c)
	c.syncLocked()
	return nil
}

func (c *wsConn) userInfo() UserInfo {
	u := c.server.currentUser(c.user)
	return UserInfo{ClientID: c.clientID, InstanceID: c.instanceID, AccountID: u.ID, Username: u.Username, DisplayName: u.DisplayName, Role: c.user.Role,
		Color: u.Color, Avatar: u.Avatar}
}

func (c *wsConn) presenceLocked() PresenceMessage {
	u := c.server.currentUser(c.user)
	return PresenceMessage{
		Type:          MsgPresence,
		DocumentID:    c.session.docID,
		ClientID:      c.clientID,
		AccountID:     u.ID,
		Username:      u.Username,
		DisplayName:   u.DisplayName,
		Color:         u.Color,
		Avatar:        u.Avatar,
		ActorID:       c.actorID,
		InstanceID:    c.instanceID,
		DeviceName:    c.deviceName,
		InstanceColor: c.instanceColor,
		LastActiveAt:  c.lastActive.UTC().Format(time.RFC3339Nano),
		Selections:    c.selections,
		Viewport:      c.viewport,
	}
}

// syncLocked sends all pending sync messages to this connection. Caller holds session.mu.
func (c *wsConn) syncLocked() {
	if c.shadow != nil {
		if _, err := c.shadow.Merge(c.session.doc); err != nil {
			log.Printf("%s: unable to update the reader shadow: %v", c.clientID, err)
		}
	}
	for range 100 {
		msg, valid := c.syncState.GenerateMessage()
		if !valid {
			return
		}
		data := msg.Bytes()
		metrics.SyncMessages.WithLabelValues(metrics.DirectionSent).Inc()
		metrics.SyncBytes.WithLabelValues(metrics.DirectionSent).Add(float64(len(data)))
		c.send(&SyncMessage{Type: MsgSyncRequest, DocumentID: c.session.docID, SyncMessage: encodeBase64(data)})
	}
}

// handleSync applies a sync message. It returns false if the connection must close.
func (c *wsConn) handleSync(m SyncMessage) bool {
	raw, err := base64.StdEncoding.DecodeString(m.SyncMessage)
	if err != nil {
		c.rejectSync(metrics.RejectInvalidMessage, "")
		c.fail(CloseProtocolError, ErrCodeBadRequest, "syncMessage is not base64")
		return false
	}
	metrics.SyncMessages.WithLabelValues(metrics.DirectionReceived).Inc()
	metrics.SyncBytes.WithLabelValues(metrics.DirectionReceived).Add(float64(len(raw)))
	// the changes are counted before automerge decodes and applies them: a small change can
	// hold millions of operations
	counts, err := scanSyncMessage(raw, syncMessageLimits())
	if errors.Is(err, errSyncMessageTooLarge) {
		log.Printf("%s: %v", c.clientID, err)
		c.rejectSync(metrics.RejectTooLarge, "")
		c.sendError(ErrCodeTooLarge, err.Error())
		c.close(CloseMessageTooBig, "sync message too large")
		return false
	}
	if err != nil {
		c.rejectSync(metrics.RejectInvalidMessage, "")
		c.fail(CloseProtocolError, ErrCodeBadRequest, "invalid sync message")
		return false
	}
	if counts.ops > heavySyncMessageOps {
		if !c.server.heavy.wait(c.user.ID, counts.ops, c.done) {
			// temporary: the client reconnects after a while and sends the message again
			c.rejectSync(metrics.RejectRateLimited, "")
			c.sendError(ErrCodeRateLimited, "too many large sync messages: try again later")
			c.close(CloseTryAgainLater, "too many large sync messages")
			return false
		}
		// taken before the session lock, see loadSlots
		loadSlots <- struct{}{}
		defer func() { <-loadSlots }()
	}
	decoded, err := automerge.LoadSyncMessage(raw)
	if err != nil {
		c.rejectSync(metrics.RejectInvalidMessage, "")
		c.fail(CloseProtocolError, ErrCodeBadRequest, "invalid sync message")
		return false
	}
	changes := decoded.Changes()

	session := c.session
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.closed {
		return false
	}

	if c.shadow != nil {
		return c.handleReaderSyncLocked(raw, changes, counts.ops)
	}
	newActors, ok := c.bindChangeActors(changes)
	if !ok {
		return false
	}

	start := time.Now()
	before := session.doc.Heads()
	if _, err = c.syncState.ReceiveMessage(raw); err != nil {
		log.Printf("%s: unable to apply sync message: %v", c.clientID, err)
		c.rejectSync(metrics.RejectApplyFailed, session.meta.Path)
		c.fail(CloseProtocolError, ErrCodeBadRequest, "unable to apply the sync message")
		return false
	}
	metrics.SyncApplyDuration.Observe(time.Since(start).Seconds())
	tooManyWaiting := false
	if len(changes) > 0 {
		tooManyWaiting = session.countWaitingLocked(c, changes, counts.ops, len(raw))
	}
	for _, actor := range newActors {
		session.announceActorLocked(actor, c.user.ID, nil)
	}
	heads := session.doc.Heads()
	if sameHeads(before, heads) {
		if tooManyWaiting {
			c.rejectWaitingLocked()
			return false
		}
		c.syncLocked()
		return true
	}
	metrics.SyncChanges.WithLabelValues(c.user.Username).Add(float64(len(changes)))
	event := SyncEvent{
		Kind: SyncEventChangesApplied, Path: session.meta.Path, User: c.user.Username, ClientID: c.clientID,
		Changes: len(changes), Bytes: len(raw), Heads: len(heads), DurationMs: milliseconds(start),
	}
	if len(changes) > 0 {
		event.Actor = changes[len(changes)-1].ActorID()
	}
	c.server.logSyncEvent(event)
	if _, err := session.text(); err != nil {
		log.Printf("%s: the document %s has no text content any more: %v", c.clientID, session.meta.Path, err)
	}
	session.countChangesLocked(changes)
	session.scheduleFlushLocked()
	session.broadcastSyncLocked()
	if c.rebased && c.server.reservations != nil {
		c.server.renames.noteRebasedActors(session.meta.UUID, actorsOf(changes), time.Now())
	}
	session.renameActorsChangedLocked(changes)
	if tooManyWaiting {
		c.rejectWaitingLocked()
		return false
	}
	return true
}

// handleReaderSyncLocked applies a sync message of a reader: changes only ever reach the private
// shadow. It returns false if the connection must close. Caller holds session.mu.
func (c *wsConn) handleReaderSyncLocked(raw []byte, changes []*automerge.Change, ops int64) bool {
	hasChanges := len(changes) > 0
	if hasChanges {
		c.rejectSync(metrics.RejectReadOnly, c.session.meta.Path)
	}
	if hasChanges && !c.warnedRO {
		c.warnedRO = true
		c.sendError(ErrCodeReadOnly, "you have read-only access, your changes are not saved")
	}
	if _, err := c.syncState.ReceiveMessage(raw); err != nil {
		c.fail(CloseProtocolError, ErrCodeBadRequest, "unable to apply the sync message")
		return false
	}
	if hasChanges {
		c.waiting.add(waitingIn(c.shadow, changes), ops, len(raw))
		if c.waiting.over(connWaiting) {
			c.rejectWaitingLocked()
			return false
		}
	}
	c.syncLocked()
	return true
}

// rejectWaitingLocked closes a connection when too many of its changes wait for changes they
// depend on (in the document, or in the reader's shadow). Only this connection is closed: the
// changes are its own, not those of others. Caller holds session.mu.
func (c *wsConn) rejectWaitingLocked() {
	log.Printf("%s: too many changes wait for missing dependencies in %s", c.clientID, c.session.meta.Path)
	c.rejectSync(metrics.RejectTooLarge, c.session.meta.Path)
	c.sendError(ErrCodeTooLarge, "too many changes wait for changes they depend on")
	c.close(CloseMessageTooBig, "too many waiting changes")
}

func (c *wsConn) bindChangeActors(changes []*automerge.Change) ([]string, bool) {
	var newActors []string
	for _, ch := range changes {
		actor := ch.ActorID()
		bound, err := c.server.actors.Bind(actor, c.user.ID)
		if err != nil {
			reason := metrics.RejectInvalidMessage
			if errors.Is(err, ErrForeignActor) {
				reason = metrics.RejectForeignActor
			}
			c.rejectSync(reason, c.session.meta.Path)
			c.failActor(err, "the message contains changes of another user's actor "+actor)
			return nil, false
		}
		if bound {
			newActors = append(newActors, actor)
		}
	}
	return newActors, true
}

// rejectSync records a sync message that is not applied. path is empty unless the caller holds
// session.mu.
func (c *wsConn) rejectSync(reason string, path string) {
	metrics.SyncRejected.WithLabelValues(reason).Inc()
	c.server.logSyncEvent(SyncEvent{Kind: SyncEventRejected, Path: path, User: c.user.Username, ClientID: c.clientID, Reason: reason})
}

func sameHeads(a, b []automerge.ChangeHash) bool {
	if len(a) != len(b) {
		return false
	}
	set := make(map[string]struct{}, len(a))
	for _, h := range a {
		set[h.String()] = struct{}{}
	}
	for _, h := range b {
		if _, ok := set[h.String()]; !ok {
			return false
		}
	}
	return true
}

func (c *wsConn) handlePresence(selections json.RawMessage, view json.RawMessage, color *string, at *PresenceIndexes) {
	metrics.PresenceMessages.Inc()
	session := c.session
	session.mu.Lock()
	defer session.mu.Unlock()
	c.selections = selections
	c.at = at
	c.lastActive = time.Now()
	switch {
	case bytes.Equal(view, jsonNull):
		c.viewport = nil
	case view != nil:
		c.viewport = view
	}
	if color != nil {
		c.instanceColor = *color
	}
	if len(selections) <= maxLastPositionSize && hasSelections(selections) {
		c.ownSelections = selections
	}
	if view != nil && !bytes.Equal(view, jsonNull) && len(view) <= maxLastPositionSize {
		c.ownViewport = view
	}
	session.rememberPositionLocked(c.user.ID, selections, view, c.lastActive)
	session.broadcastLocked(c.presenceLocked(), c)
}

// StateDir returns the state directory
func (s *SyncServer) StateDir() string {
	return s.store.Dir()
}
