package reservations

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/collab"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/itemids"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/metrics"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
)

// Item modes of files
const (
	ModeCreate  = "create"
	ModeReplace = "replace"
)

type (
	// RegisterRequest is the body of POST /reservations/
	RegisterRequest struct {
		Device string `json:"device"`
		Items  []Item `json:"items"`
	}

	// Item is one item of a registration
	Item struct {
		ReservationID string         `json:"reservationId"`
		Type          string         `json:"type"`
		Path          string         `json:"path"`
		SHA256        string         `json:"sha256,omitempty"`
		Size          int64          `json:"size,omitempty"`
		MimeType      string         `json:"mimeType,omitempty"`
		Mode          string         `json:"mode,omitempty"`
		Base          *Base          `json:"base,omitempty"`
		Documents     []DocumentLink `json:"documents,omitempty"`
		DocumentState string         `json:"documentState,omitempty"`
	}

	// Base is the version a replace replaces
	Base struct {
		SHA256 string `json:"sha256"`
	}

	// Result is the answer for one item
	Result struct {
		ReservationID string         `json:"reservationId"`
		State         string         `json:"state"`
		Path          string         `json:"path,omitempty"`
		ID            string         `json:"id,omitempty"`
		Renamed       bool           `json:"renamed"`
		Received      *int64         `json:"received,omitempty"`
		Resource      *wiki.Resource `json:"resource,omitempty"`
		// Epoch and Heads are those of an adopted page: the client re-keys its copy with them
		Epoch string   `json:"epoch,omitempty"`
		Heads []string `json:"heads,omitempty"`
		// KeptBoth is set for a replace whose file had changed: the new version goes to Path
		// next to it, and the links stay on that version. Recreated is set for a replace whose
		// file had been deleted: the new version goes to its old path.
		KeptBoth  *KeptBoth `json:"keptBoth,omitempty"`
		Recreated bool      `json:"recreated,omitempty"`
		Reason    string    `json:"reason,omitempty"`
		Message   string    `json:"message,omitempty"`
		// Field is the malformed field of an item rejected with invalid
		Field string `json:"field,omitempty"`

		// Type and RequestedPath are those of the item; Created is true when this call created
		// the page or folder (for the commit and the feed); Recovered is true for a page adopted
		// before whose registration was not stored (committed again, a commit without changes is
		// none)
		Type          string `json:"-"`
		RequestedPath string `json:"-"`
		Created       bool   `json:"-"`
		Recovered     bool   `json:"-"`
	}

	// rejection is why an item is rejected
	rejection struct {
		reason  string
		message string
	}

	// prepared is what is known about an item before the tree lock: the pages it names and
	// whether it is rejected already
	prepared struct {
		documents []DocumentLink
		rejected  *rejection
		// repeated is true when the item was done already: only its pages were checked
		repeated bool
		// client is the checked state of a page
		client *collab.ClientDocument
		// hashes are those of the files a replace may target
		hashes fileHashes
	}
)

func reject(reason string, format string, args ...any) *rejection {
	return &rejection{reason: reason, message: fmt.Sprintf(format, args...)}
}

// Register registers the items of an account, see docs/offline-resources.md section 5. The
// results are in the order of the items. Only a call with too many items or with a
// reservationId twice (KindInvalid) changes nothing; everything else, also a malformed item, is
// answered per item.
func (m *Manager) Register(accountID string, req *RegisterRequest) ([]*Result, error) {
	if len(req.Items) > MaxItems {
		return nil, invalid("at most %d items per registration", MaxItems)
	}
	// a client bug, and the results of such a call could not be told apart by id
	seen := make(map[string]bool, len(req.Items))
	for _, it := range req.Items {
		if it.ReservationID != "" && seen[it.ReservationID] {
			return nil, invalid("the reservationId %s appears twice in the call", echoID(it.ReservationID))
		}
		seen[it.ReservationID] = true
	}
	// malformed items are answered at once; a file that names a malformed page of the call is
	// rejected with page-rejected like one that names a rejected page
	results := m.validate(req.Items)
	device := cleanDevice(req.Device)

	// folders first, then pages, then files: a page or file may lie in a folder of the same
	// call, and a file may name a page of the same call
	order := make([]int, len(req.Items))
	callPages := map[string]bool{}
	for i := range req.Items {
		order[i] = i
		if req.Items[i].Type == wiki.TypeDocument {
			callPages[req.Items[i].ReservationID] = true
		}
	}
	sort.SliceStable(order, func(a, b int) bool {
		return typeRank(req.Items[order[a]].Type) < typeRank(req.Items[order[b]].Type)
	})

	// the pages, their states and actors, before the locks: finding a page by id takes the lock
	// of the sync server, which comes before fsLock
	preps := make([]*prepared, len(req.Items))
	for i := range req.Items {
		if results[i] == nil {
			preps[i] = m.prepare(accountID, &req.Items[i], callPages)
		}
	}

	// page registrations hold the lock of the sync server around fsLock, so no document can be
	// opened at a path between the decision and the adoption (lock order s.mu, fsLock)
	unlockSync := func() {}
	if len(callPages) > 0 {
		unlockSync = m.sync.LockSync()
	}
	m.tm.LockFS()
	treeChanged := false
	pagesDone := false
	for _, i := range order {
		it := &req.Items[i]
		if preps[i] == nil {
			// malformed
			continue
		}
		if it.Type == wiki.TypeResource && !pagesDone {
			pagesDone = true
			if treeChanged {
				// the adopted pages are in the tree before the files that name them
				m.tm.CreateItemTree()
				treeChanged = false
			}
			m.resolveCallPages(req.Items, results, preps)
			// the files need only fsLock: the sync server goes on while they are hashed
			unlockSync()
			unlockSync = func() {}
		}
		var created bool
		switch it.Type {
		case wiki.TypeSection:
			results[i], created = m.placeSection(accountID, device, it, preps[i])
		case wiki.TypeDocument:
			results[i], created = m.placePage(accountID, device, it, preps[i])
		default:
			results[i], created = m.place(accountID, device, it, preps[i])
		}
		results[i].Type, results[i].RequestedPath = it.Type, it.Path
		treeChanged = treeChanged || created
	}
	if treeChanged {
		m.tm.CreateItemTree()
	}
	// the resources of items that were done with a file already there
	for _, r := range results {
		if r.Type == wiki.TypeResource && r.State == StateDone && r.Resource == nil && r.Path != "" {
			r.Resource = m.tm.ResourceAt(r.Path)
		}
	}
	m.tm.UnlockFS()
	unlockSync()

	// the pages' own links and the late fix, as server changes after the adopted heads
	for i, r := range results {
		if r.Type == wiki.TypeDocument && r.Created {
			m.sync.FinishAdoption(req.Items[i].ReservationID, req.Items[i].Path)
		}
	}

	for i, r := range results {
		typ := req.Items[i].Type
		if typ != wiki.TypeResource && typ != wiki.TypeDocument && typ != wiki.TypeSection {
			// no label values from the request
			typ = ReasonInvalid
		}
		metrics.ReservationRegistrations.WithLabelValues(typ, r.State).Inc()
		if r.State == StateRejected {
			metrics.ReservationRejections.WithLabelValues(r.Reason).Inc()
		}
	}
	if len(results) > 0 {
		m.sync.ReservationsChanged()
	}
	return results, nil
}

// validate checks the form of the items. It returns the answer for each item that is malformed:
// rejected with invalid and the field, nothing stored. One malformed item does not hold up the
// others a client has queued.
func (m *Manager) validate(items []Item) []*Result {
	results := make([]*Result, len(items))
	for i := range items {
		if f, msg := validateItem(&items[i]); f != "" {
			reason := ReasonInvalid
			if strings.HasPrefix(f, "documents[") && strings.HasSuffix(f, "].id") {
				// a page named by something that is no item id
				reason = ReasonInvalidDocument
			}
			results[i] = &Result{ReservationID: echoID(items[i].ReservationID), State: StateRejected, Reason: reason,
				Field: f, Message: msg}
		}
	}
	return results
}

// maxEchoedID is the length of a reservationId that is echoed in an answer: a valid one has 36
const maxEchoedID = 64

// echoID is a reservationId to echo in an answer, cut to maxEchoedID bytes at a character
func echoID(id string) string {
	if len(id) <= maxEchoedID {
		return id
	}
	cut := maxEchoedID
	for cut > 0 && !utf8.RuneStart(id[cut]) {
		cut--
	}
	return id[:cut]
}

// validateItem checks the form of an item; it returns the malformed field and why, "" when
// the item is well-formed. Fields of a page link are named like documents[2].actorId. The
// names are a contract, listed in the OpenAPI (ReservationResult.field).
func validateItem(it *Item) (field string, message string) {
	if !ValidReservationID(it.ReservationID) {
		return "reservationId", "reservationId must be a UUID in lowercase canonical form"
	}
	switch it.Type {
	case wiki.TypeResource, wiki.TypeDocument, wiki.TypeSection:
	default:
		return "type", "type must be resource, document or section"
	}
	switch it.Mode {
	case ModeCreate, "":
		if it.Base != nil {
			return "base", "base is only for mode replace"
		}
	case ModeReplace:
		if it.Type != wiki.TypeResource {
			return "mode", "only files can be replaced"
		}
		if it.Base == nil || !sha256Pattern.MatchString(it.Base.SHA256) {
			return "base.sha256", "a replace needs base.sha256, 64 lowercase hex digits"
		}
		if len(it.Documents) > 0 {
			return "documents", "a replace names no pages: the links stay as they are"
		}
	default:
		return "mode", "mode must be create or replace"
	}
	if it.Path == "" || len(it.Path) > maxPathLength {
		return "path", fmt.Sprintf("path is required, at most %d bytes", maxPathLength)
	}
	if it.Type == wiki.TypeResource {
		if !sha256Pattern.MatchString(it.SHA256) {
			return "sha256", "sha256 must be 64 lowercase hex digits"
		}
		if it.Size <= 0 || it.Size > MaxDeclaredSize {
			return "size", fmt.Sprintf("size must be positive and at most %d", int64(MaxDeclaredSize))
		}
		if len(it.MimeType) > maxMimeTypeLength || strings.ContainsFunc(it.MimeType, unicode.IsControl) {
			return "mimeType", fmt.Sprintf("mimeType must be at most %d characters, without control characters", maxMimeTypeLength)
		}
	}
	if it.Type == wiki.TypeSection && len(it.Documents) > 0 {
		return "documents", "a folder names no pages"
	}
	if len(it.Documents) > MaxDocuments {
		return "documents", fmt.Sprintf("at most %d documents", MaxDocuments)
	}
	for j, d := range it.Documents {
		if err := collab.ValidateActorID(d.ActorID); err != nil {
			return fmt.Sprintf("documents[%d].actorId", j), "invalid actorId"
		}
		if d.ID == "" {
			return fmt.Sprintf("documents[%d].id", j), "the id of the page is required"
		}
		if !validItemID(d.ID) {
			return fmt.Sprintf("documents[%d].id", j), "the id of the page is no item id"
		}
		if len(d.ID)+len(d.Path)+len(d.Destination) > maxDocumentLinkLength {
			return fmt.Sprintf("documents[%d]", j), fmt.Sprintf("the fields are longer than %d bytes together", maxDocumentLinkLength)
		}
	}
	return "", ""
}

// legacyIDPattern is an item id from before the registry: the decimal xxhash64 of a path
var legacyIDPattern = regexp.MustCompile(`^[0-9]{1,20}$`)

// validItemID reports whether id has the form of an item id: a UUID or a legacy id
func validItemID(id string) bool {
	return ValidReservationID(id) || legacyIDPattern.MatchString(id)
}

// typeRank is the order in which a registration places its items: folders, pages, files
func typeRank(itemType string) int {
	switch itemType {
	case wiki.TypeSection:
		return 0
	case wiki.TypeDocument:
		return 1
	}
	return 2
}

// prepare checks what can be checked before the locks: the path, a page's state, the actors
// (unbound ones are bound to the account now) and the pages an item names. callPages are the
// reservation ids of the pages of the same call.
func (m *Manager) prepare(accountID string, it *Item, callPages map[string]bool) *prepared {
	p := &prepared{}
	if cur := m.get(it.ReservationID); cur != nil && cur.State == StateDone && cur.AccountID == accountID && cur.Type == it.Type {
		// nothing is decided or adopted again, so only the pages matter: others may have edited a
		// page since, and its state then holds changes of their actors
		p.repeated = true
		m.prepareDocuments(accountID, it, nil, callPages, p)
		return p
	}
	if _, err := validatePath(it.Path); err != nil {
		p.rejected = err
		return p
	}
	var actors []string
	switch it.Type {
	case wiki.TypeSection:
		return p
	case wiki.TypeDocument:
		// the tree takes only .md as a page
		if !strings.HasSuffix(it.Path, wiki.MarkdownFileExtension) || it.Path == wiki.MarkdownFileExtension ||
			strings.HasSuffix(it.Path, "/"+wiki.MarkdownFileExtension) {
			p.rejected = reject(ReasonInvalidName, "a page needs a name that ends in .md")
			return p
		}
		state, err := base64.StdEncoding.DecodeString(it.DocumentState)
		if err != nil {
			p.rejected = reject(ReasonInvalidDocument, "documentState is no base64: %v", err)
			return p
		}
		if p.client, err = collab.ParseClientDocument(state); err != nil {
			p.rejected = reject(ReasonInvalidDocument, "%v", err)
			return p
		}
		actors = append(actors, p.client.Actors...)
	default:
		if it.Size > m.cfg.MaxUploadBytes {
			p.rejected = reject(ReasonTooLarge, "the file is larger than %d bytes", m.cfg.MaxUploadBytes)
			return p
		}
		if strings.HasSuffix(strings.ToLower(it.Path), wiki.MarkdownFileExtension) {
			p.rejected = reject(ReasonInvalidName, "a file cannot be a page (.md)")
			return p
		}
		if mode, _ := itemMode(it); mode == ModeReplace {
			// a repeated registration of a pending or done replace decides nothing again
			if cur := m.get(it.ReservationID); cur == nil || !cur.pending() && cur.State != StateDone {
				p.hashes = m.hashReplace(it.Path)
			}
		}
	}
	m.prepareDocuments(accountID, it, actors, callPages, p)
	return p
}

// prepareDocuments checks the actors of an item, those of the state of a page (actors) and those
// of the page links, binds the unbound ones to the account and finds the pages the item names
func (m *Manager) prepareDocuments(accountID string, it *Item, actors []string, callPages map[string]bool, p *prepared) {
	for _, d := range it.Documents {
		actors = append(actors, d.ActorID)
	}
	for _, actor := range actors {
		if owner := m.sync.ActorOwner(actor); owner != "" && owner != accountID {
			p.rejected = reject(ReasonForeignActor, "actor %s belongs to another account", actor)
			return
		}
	}
	for _, actor := range actors {
		if err := m.sync.BindActor(actor, accountID); err != nil {
			if errors.Is(err, collab.ErrForeignActor) {
				p.rejected = reject(ReasonForeignActor, "actor %s belongs to another account", actor)
				return
			}
			log.Printf("Unable to bind actor %s: %v", actor, err)
		}
	}
	found, inCall := 0, 0
	for _, d := range it.Documents {
		d.CurrentPath, d.PageUUID, d.inCall = "", "", false
		if callPages[d.ID] && d.ID != it.ReservationID {
			// a page of the same call: its id and the uuid of its state are its reservation id.
			// Placed before the files; found after the pages, see resolveCallPages
			d.PageUUID, d.inCall = d.ID, true
			inCall++
		} else {
			d.CurrentPath, d.PageUUID, _ = m.sync.DocumentByID(d.ID)
		}
		if d.CurrentPath != "" {
			found++
		}
		p.documents = append(p.documents, d)
	}
	// a page linked from pages that are gone is still created; a file is not
	if it.Type == wiki.TypeResource && len(it.Documents) > 0 && found == 0 && inCall == 0 {
		p.rejected = reject(ReasonPageDeleted, "every page that links to the file was deleted")
	}
}

// resolveCallPages finds the pages of the same call that the files name, after the pages were
// placed: a page that was created is there, a rejected one is not. A file that names only pages
// that are gone or were rejected in this call is rejected with page-rejected. Caller holds fsLock.
func (m *Manager) resolveCallPages(items []Item, results []*Result, preps []*prepared) {
	pages := map[string]*Result{}
	for i := range items {
		// the first item with the id: a later one is a malformed duplicate
		if _, seen := pages[items[i].ReservationID]; !seen && items[i].Type == wiki.TypeDocument && results[i] != nil {
			pages[items[i].ReservationID] = results[i]
		}
	}
	for i := range items {
		p := preps[i]
		if items[i].Type != wiki.TypeResource || p == nil || p.rejected != nil {
			continue
		}
		found, rejected := 0, false
		for j := range p.documents {
			d := &p.documents[j]
			if d.inCall {
				if r := pages[d.PageUUID]; r != nil && r.State == StateDone {
					d.CurrentPath = r.Path
				} else {
					rejected = true
				}
			}
			if d.CurrentPath != "" {
				found++
			}
		}
		if len(p.documents) > 0 && found == 0 {
			if rejected {
				p.rejected = reject(ReasonPageRejected, "every page that links to the file was rejected")
			} else {
				p.rejected = reject(ReasonPageDeleted, "every page that links to the file was deleted")
			}
		}
	}
}

// recheckDocuments checks again, under fsLock, that the pages the item names are still there: one
// that moved since prepare is found again by the uuid of its state, one deleted since no longer
// counts. It returns page-deleted when none is left. Caller holds fsLock.
func (m *Manager) recheckDocuments(p *prepared) *rejection {
	if len(p.documents) == 0 {
		return nil
	}
	found := 0
	for i := range p.documents {
		d := &p.documents[i]
		if d.CurrentPath != "" && !m.inTree(d.CurrentPath) {
			d.CurrentPath = ""
			if d.PageUUID != "" {
				// the state store and the tree only: no lock of the sync server under fsLock
				if p, ok := m.sync.DocumentPathByUUID(d.PageUUID); ok && m.inTree(p) {
					d.CurrentPath = p
				}
			}
		}
		if d.CurrentPath != "" {
			found++
		}
	}
	if found == 0 {
		return reject(ReasonPageDeleted, "every page that links to the file was deleted")
	}
	return nil
}

// inTree reports whether a page is in the tree
func (m *Manager) inTree(relPath string) bool {
	return m.tm.DocumentAt(relPath) != nil
}

// place decides the state of an item: the current state of a repeated registration, or a new
// reservation. created is true when it created folders. Caller holds fsLock: every change that
// takes a path holds it, so a path that is free here stays free until the item is saved. mu is
// only held for short moments, so the late fix (which asks for reserved paths while holding a
// session lock) never waits for a file to be hashed.
func (m *Manager) place(accountID string, device string, it *Item, p *prepared) (*Result, bool) {
	now := m.now().UTC()
	m.mu.Lock()
	current := m.items[it.ReservationID]
	m.mu.Unlock()
	var existing *Reservation
	if current != nil {
		existing = current.clone()
	}
	// checked here, under fsLock, so a registration of the same id at the same time cannot slip
	// in between; neither answer changes the stored reservation
	if existing != nil && existing.AccountID != accountID {
		return &Result{ReservationID: it.ReservationID, State: StateRejected, Reason: ReasonForeignReservation,
			Message: "the reservation id belongs to another account"}, false
	}
	mode, base := itemMode(it)
	otherFile := existing != nil && (existing.SHA256 != it.SHA256 || existing.Size != it.Size)
	otherBase := existing != nil && (existingMode(existing) != mode || existing.Base != base)
	changed := otherFile || otherBase
	if changed && (existing.State == StateDone || existing.pending() && existing.Received > 0) {
		received := existing.Received
		return &Result{ReservationID: it.ReservationID, State: StateRejected, Reason: ReasonChanged, Received: &received,
			Message: "the reservation already has bytes of another file: cancel it first, or register with a new reservationId"}, false
	}
	if existing != nil && existing.State == StateDone {
		return m.repeatDone(existing, p), false
	}
	if p.repeated {
		// its row was removed since prepare, which left out the checks of a new registration
		return internalResult(it.ReservationID), false
	}
	if p.rejected == nil {
		p.rejected = m.recheckDocuments(p)
	}
	r := &Reservation{
		ReservationID: it.ReservationID,
		AccountID:     accountID,
		Type:          it.Type,
		RequestedPath: it.Path,
		SHA256:        it.SHA256,
		Size:          it.Size,
		MimeType:      it.MimeType,
		Device:        device,
		Documents:     p.documents,
		Mode:          mode,
		Base:          base,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if existing != nil {
		r.CreatedAt = existing.CreatedAt
	}
	rej := p.rejected
	if rej == nil {
		m.mu.Lock()
		rej = m.checkQuotaLocked(r)
		m.mu.Unlock()
	}
	if rej != nil {
		return m.storeRejection(r, current, rej), false
	}
	if existing != nil && existing.pending() && !otherBase {
		// a repeated registration: the reservation stays, with the newest metadata
		r.Path, r.State, r.Received, r.Renamed = existing.Path, existing.State, existing.Received, existing.Renamed
		r.Outcome, r.KeptBoth = existing.Outcome, existing.KeptBoth
		if existing.Received > 0 {
			r.SHA256, r.Size = existing.SHA256, existing.Size
		}
		r.ItemID = existing.ItemID
		return m.store(r, current), false
	}
	join, rej := m.checkID(accountID, it.Type, it.ReservationID)
	if rej != nil {
		return m.storeRejection(r, current, rej), false
	}
	if join != "" {
		// the file of an earlier try is there, maybe moved since: joined only if it has the
		// registered bytes, else the client's version would be lost
		sha, size, err := m.fileAt(join)
		if err != nil {
			log.Printf("Unable to hash %s for reservation %s: %v", join, r.ReservationID, err)
			return internalResult(r.ReservationID), false
		}
		if sha != it.SHA256 {
			return &Result{ReservationID: it.ReservationID, State: StateRejected, Reason: ReasonChanged, Path: join,
				ID: it.ReservationID, Message: "the file of this reservation id has other bytes: replace it, or register with a new reservationId"}, false
		}
		r.Path, r.Renamed, r.ItemID = join, join != it.Path, it.ReservationID
		r.SHA256, r.Size = sha, size
		r.State, r.Received = StateDone, size
		return m.store(r, current), false
	}

	// a new reservation, or a new try of a rejected, expired or cancelled one
	if mode == ModeReplace {
		return m.placeReplace(r, current, it, p.hashes)
	}
	decision, rej := m.decidePath(m.mapAccountFolders(accountID, it.Path), it.SHA256, it.Size, r.ReservationID, 1, nil)
	if rej != nil {
		return m.storeRejection(r, current, rej), decision.created
	}
	r.Path = decision.path
	r.Renamed = decision.path != it.Path
	r.State, r.ItemID = StateRegistered, r.ReservationID
	if decision.done {
		// the same file is there: the registration joins it
		r.State, r.Received, r.ItemID = StateDone, r.Size, m.idAt(r.Path)
	}
	res := m.store(r, current)
	if res.State != StateRejected && r.Renamed {
		metrics.ReservationRenames.WithLabelValues("registration").Inc()
	}
	return res, decision.created
}

// repeatDone answers a repeated registration of an item that is done: it stays as it is. After an
// epoch rebase the client has a new actor in a page, whose links to a renamed item need a rename
// record too, see docs/offline-resources.md sections 5 and 8. The pages and actors are checked as
// for a new registration, but if they fail, only the records are left out. Caller holds fsLock.
func (m *Manager) repeatDone(r *Reservation, p *prepared) *Result {
	rej := p.rejected
	if rej == nil && r.Type == wiki.TypeResource {
		rej = m.recheckDocuments(p)
	}
	// deleted since, or another item took its place: a link must not be taken there. A row from
	// before the item ids may not know its item.
	there := r.ItemID != "" && m.idAt(r.Path) == r.ItemID
	m.mu.Lock()
	res := m.result(r)
	var pages []string
	switch {
	case rej != nil:
		log.Printf("No rename records for the repeated registration %s: %s", r.ReservationID, rej.message)
	case there && res.State == StateDone && len(p.documents) > 0 && m.activeLocked(r.ReservationID):
		c := r.clone()
		c.Documents = p.documents
		pages = m.recordRenamesLocked(c, "")
	}
	m.mu.Unlock()
	m.schedule(pages)
	return res
}

// store saves a reservation unless it changed since it was read as current (a cancel at the
// same time), and returns the answer for the reservation as it is now
func (m *Manager) store(r *Reservation, current *Reservation) *Result {
	m.mu.Lock()
	if now := m.items[r.ReservationID]; now != current && now != nil {
		defer m.mu.Unlock()
		return m.result(now)
	}
	if err := m.saveLocked(r); err != nil {
		m.mu.Unlock()
		log.Printf("Unable to save reservation %s: %v", r.ReservationID, err)
		return &Result{ReservationID: r.ReservationID, State: StateRejected, Reason: "internal", Message: "the server cannot store the registration"}
	}
	var pages []string
	if r.State != StateRejected {
		// the client's links to the requested path get the final path, see section 8; a new
		// try of an earlier registration updates its records
		pages = m.recordRenamesLocked(r, "")
	}
	res := m.result(r)
	m.mu.Unlock()
	m.schedule(pages)
	return res
}

// fileAt returns the sha256 and the size of the file at a path of the docs folder. Caller holds
// fsLock.
func (m *Manager) fileAt(rel string) (sha string, size int64, err error) {
	abs, err := m.abs(rel)
	if err != nil {
		return "", 0, err
	}
	info, err := os.Lstat(abs)
	if err != nil {
		return "", 0, err
	}
	if !info.Mode().IsRegular() {
		return "", 0, fmt.Errorf("%s is no regular file", rel)
	}
	sha, err = wiki.FileSHA256(abs)
	return sha, info.Size(), err
}

// internalResult is the answer for an item the server could not decide: nothing is stored, the
// client registers it again
func internalResult(id string) *Result {
	return &Result{ReservationID: id, State: StateRejected, Reason: ReasonInternal,
		Message: "the server cannot store the registration: register it again"}
}

// storeRejection stores a rejected registration; a reservation it had is released
func (m *Manager) storeRejection(r *Reservation, current *Reservation, rej *rejection) *Result {
	if rej.reason == ReasonInternal {
		// not stored: the reservation stays as it was, the client registers again
		return &Result{ReservationID: r.ReservationID, State: StateRejected, Reason: ReasonInternal, Message: rej.message}
	}
	r.State, r.Reason, r.Message, r.Received = StateRejected, rej.reason, rej.message, 0
	// the path a client asked for, for the list, unless it is no valid path
	if rej.reason != ReasonInvalidName && rej.reason != ReasonBlocked {
		r.Path = r.RequestedPath
	}
	res := m.store(r, current)
	if res.State == StateRejected && current != nil && current.pending() {
		m.removePart(r.ReservationID)
	}
	return res
}

// checkID decides a new registration by the registry row of its reservation id, see
// docs/stable-ids.md section 7. An id the registry does not know is free, unless it is the uuid
// of a document state. A live row of the same type that a reservation of the account created is
// the item of an earlier try of this registration whose answer was lost (a crash after the item
// was written, before the registration was stored): join is its current path, and nothing is
// created. Any other row, a missing or deleted one too, gives id-exists. Caller holds fsLock.
func (m *Manager) checkID(accountID string, itemType string, id string) (join string, rej *rejection) {
	item, ok, err := m.tm.Registry().Item(id)
	if err != nil {
		log.Printf("Unable to check the reservation id %s: %v", id, err)
		return "", reject(ReasonInternal, "the server cannot check the id: register it again later")
	}
	if ok {
		if item.State == itemids.StateLive && item.Origin == itemids.OriginReservation && item.AccountID == accountID &&
			item.Type == itemType {
			return item.Path, nil
		}
		return "", reject(ReasonIDExists, "an item with the id %s exists or existed: register with a new reservationId", id)
	}
	if m.sync.UUIDExists(id) {
		return "", reject(ReasonIDExists, "a page with the uuid %s exists or existed: register with a new reservationId", id)
	}
	return "", nil
}

// lockedResult is result with mu taken
func (m *Manager) lockedResult(r *Reservation) *Result {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.result(r)
}

// result is the answer for a reservation. Caller holds mu.
func (m *Manager) result(r *Reservation) *Result {
	res := &Result{ReservationID: r.ReservationID, State: r.State, Path: r.Path, Renamed: r.Renamed, Reason: r.Reason, Message: r.Message}
	switch r.State {
	case StateRegistered, StateReceiving:
		res.State = StateRegistered
		received := r.Received
		res.Received = &received
	case StateRejected:
		return res
	}
	if r.Mode == ModeReplace {
		if r.Outcome == OutcomeKeptBoth && r.KeptBoth != nil {
			kb := *r.KeptBoth
			res.KeptBoth = &kb
		}
		res.Recreated = r.Outcome == OutcomeRecreated
	}
	if r.Type == wiki.TypeDocument {
		// the page may have moved alone since, or have been deleted: then no id is given, which
		// could be that of another page created at the path later
		p, ok := m.pagePath(r)
		if !ok {
			return &Result{ReservationID: r.ReservationID, State: StateRejected, Reason: ReasonPageDeleted,
				Message: "the page was created and deleted since: register it with a new reservationId to create it again"}
		}
		res.Path = p
		// also right when the state was lost: the client has these heads, and an epoch the server
		// does not know leads to a rebase of what the client wrote since
		res.Epoch, res.Heads = r.Epoch, append([]string(nil), r.Heads...)
	}
	res.ID = m.IDOf(r)
	return res
}

// pagePath returns the current path of the page of a registration: that of its state, or, when
// the server lost the state (a state directory restored in part, a corrupt state), that of the
// live page with its item id. ok is false for a page that is gone.
func (m *Manager) pagePath(r *Reservation) (string, bool) {
	if p, _, ok := m.sync.StateByUUID(r.ReservationID); ok {
		return p, true
	}
	if r.ItemID == "" {
		return "", false
	}
	p, itemType, ok := m.tm.Registry().Path(r.ItemID)
	return p, ok && itemType == wiki.TypeDocument
}

// IDOf returns the item id of a registration: the item it creates or joins, "" for a rejected
// one
func (m *Manager) IDOf(r *Reservation) string {
	if r.ItemID != "" || r.State != StateDone {
		return r.ItemID
	}
	// a file that joined a file the registry did not know at the time
	return m.idAt(r.Path)
}

// checkQuotaLocked checks the limits of the account with the new registration. Caller holds mu.
func (m *Manager) checkQuotaLocked(r *Reservation) *rejection {
	count, bytes := 1, min(r.Size, m.cfg.MaxUploadBytes)
	for _, other := range m.items {
		if other.AccountID != r.AccountID || other.ReservationID == r.ReservationID || !other.counts() {
			continue
		}
		count++
		if other.pending() {
			// rejected registrations hold no path and no bytes: they count only by number
			bytes += min(other.Size, m.cfg.MaxUploadBytes)
		}
	}
	if count > m.cfg.MaxPending {
		return reject(ReasonQuota, "more than %d pending files", m.cfg.MaxPending)
	}
	if bytes > m.cfg.MaxPendingBytes {
		return reject(ReasonQuota, "more than %d bytes of pending files", m.cfg.MaxPendingBytes)
	}
	return nil
}

// checkPages checks the limit of the registrations of pages and folders that an account has in
// the table, created, rejected or expired: a new one would be above it. They hold no path and no
// bytes, but every one is a row. A repeated registration of a stored one adds no row.
func (m *Manager) checkPages(accountID string, current *Reservation, it *Item) *Result {
	if current != nil {
		return nil
	}
	m.mu.Lock()
	count := 1
	for _, other := range m.items {
		if other.AccountID == accountID && other.Type != wiki.TypeResource {
			count++
		}
	}
	m.mu.Unlock()
	if count <= m.cfg.MaxPages {
		return nil
	}
	return &Result{ReservationID: it.ReservationID, State: StateRejected, Reason: ReasonQuota,
		Message: fmt.Sprintf("more than %d pages and folders registered: register again later", m.cfg.MaxPages)}
}

// validatePath checks the form of a path a client asked for: relative to the docs folder, no
// empty, hidden or invalid segments
func validatePath(p string) ([]string, *rejection) {
	if strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") || path.Clean(p) != p {
		return nil, reject(ReasonInvalidName, "the path must be relative to the docs folder, without ./ and ../")
	}
	segments := strings.Split(p, "/")
	for _, s := range segments {
		if err := wiki.ValidateName(s); err != nil || !utf8.ValidString(s) {
			return nil, reject(ReasonInvalidName, "invalid name %q", s)
		}
	}
	return segments, nil
}

// pathDecision is where an item goes
type pathDecision struct {
	path string
	// done is true when the same file is already at the path
	done bool
	// created is true when folders were created
	created bool
}

// decidePathLocked decides the final path of a file, see docs/offline-resources.md section 6:
// the requested folder mapped through the redirect table, missing folders created, a taken name
// replaced by the next free one. The same file at the requested path is no conflict: the item is
// done. except is the reservation itself; first is the first number to try (1 is the name
// itself, 2 is name-2). taken, if set, reports more paths as taken. Caller holds fsLock, not mu.
func (m *Manager) decidePath(requested string, sha string, size int64, except string, first int, taken func(string) bool) (pathDecision, *rejection) {
	if _, rej := validatePath(requested); rej != nil {
		return pathDecision{}, rej
	}
	rel := m.mapMovedFolder(requested)
	blocked := m.tm.BlockedPaths()
	if isBlocked(blocked, rel) {
		return pathDecision{}, reject(ReasonBlocked, "%s is excluded from the wiki", rel)
	}
	dir, name := path.Split(rel)
	dir = strings.TrimSuffix(dir, "/")
	missing, rej := m.checkParents(dir, except)
	if rej != nil {
		return pathDecision{}, rej
	}
	var decision pathDecision
	stem, ext := splitName(name)
	for i := max(first, 1); ; i++ {
		if i > maxFreeNameAttempts {
			return pathDecision{}, reject(ReasonInvalidName, "no free name for %s", rel)
		}
		candidate := name
		if i > 1 {
			candidate = stem + "-" + strconv.Itoa(i) + ext
		}
		p := path.Join(dir, candidate)
		if isBlocked(blocked, p) || m.blocks(p, except) || taken != nil && taken(p) {
			continue
		}
		if !missing {
			abs, err := m.abs(p)
			if err != nil {
				return pathDecision{}, reject(ReasonInvalidName, "%v", err)
			}
			info, err := os.Lstat(abs)
			if err == nil {
				// only a file of the same size is hashed: this runs under fsLock
				if i == 1 && info.Mode().IsRegular() && sha != "" && info.Size() == size && hasSHA256(abs, sha) {
					return pathDecision{path: p, done: true}, nil
				}
				continue
			}
			if !errors.Is(err, fs.ErrNotExist) {
				log.Printf("Unable to check %s: %v", p, err)
				continue
			}
		}
		decision.path = p
		break
	}
	if missing {
		if err := m.mkdirAll(dir, "", ""); err != nil {
			log.Printf("Unable to create the folder %s: %v", dir, err)
			return pathDecision{}, reject(ReasonInvalidName, "the folder %s cannot be created", dir)
		}
		decision.created = true
	}
	return decision, nil
}

// checkParentsLocked checks the folders of a path: no parent may be a file, a symlink or the
// path of a reserved file. missing is true when a folder does not exist yet. Caller holds fsLock.
func (m *Manager) checkParents(dir string, except string) (missing bool, rej *rejection) {
	if dir == "" {
		return false, nil
	}
	segments := strings.Split(dir, "/")
	for i := range segments {
		p := strings.Join(segments[:i+1], "/")
		if m.reservedBy(p, except) {
			return false, reject(ReasonParentIsFile, "a file is on its way to %s", p)
		}
		if missing {
			continue
		}
		abs, err := m.abs(p)
		if err != nil {
			return false, reject(ReasonInvalidName, "%v", err)
		}
		info, err := os.Lstat(abs)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			missing = true
		case err != nil:
			log.Printf("Unable to check the folder %s: %v", p, err)
			return false, reject(ReasonInvalidName, "the folder %s cannot be read", p)
		case info.Mode()&fs.ModeSymlink != 0:
			return false, reject(ReasonBlocked, "%s is a symbolic link", p)
		case !info.IsDir():
			return false, reject(ReasonParentIsFile, "%s is a file", p)
		}
	}
	return missing, nil
}

// mapMovedFolder maps a path whose folder (or a parent of it) was moved to where the folder is
// now, as a move would have taken the item along. A folder that exists stays.
func (m *Manager) mapMovedFolder(rel string) string {
	dir := path.Dir(rel)
	for dir != "." && dir != "" {
		abs, err := m.abs(dir)
		if err != nil {
			log.Printf("Unable to map %s: %v", rel, err)
			return rel
		}
		if info, err := os.Stat(abs); err == nil && info.IsDir() {
			return rel
		}
		if item, ok := m.sync.MovedFrom(dir); ok && item.Type == wiki.TypeSection {
			if mapped, ok := wiki.MovePath(rel, dir, item.Path); ok {
				return mapped
			}
		}
		dir = path.Dir(dir)
	}
	return rel
}

// isBlocked reports whether a path is on the blacklist or an extra_css file, or inside one
func isBlocked(blocked []string, p string) bool {
	return slices.ContainsFunc(blocked, func(b string) bool { return wiki.IsInside(p, b) })
}

// abs is the absolute path of a path relative to the docs folder
func (m *Manager) abs(rel string) (string, error) {
	return wiki.Within(m.tm.RootPath(), filepath.FromSlash(rel))
}

// mkdirAll creates a folder relative to the docs folder, with its parents. Every new folder
// gets a new id in the item registry; the folder rel itself gets leafID if it is set, as the item
// of the reservation of the account. Caller holds fsLock.
func (m *Manager) mkdirAll(rel string, leafID string, accountID string) error {
	if _, err := m.abs(rel); err != nil {
		return err
	}
	dir := ""
	for name := range strings.SplitSeq(rel, "/") {
		dir = path.Join(dir, name)
		abs, err := m.abs(dir)
		if err != nil {
			return err
		}
		if info, err := os.Stat(abs); err == nil && info.IsDir() {
			continue
		}
		id, origin, account := itemids.NewID(), itemids.OriginServer, ""
		if dir == rel && leafID != "" {
			id, origin, account = leafID, itemids.OriginReservation, accountID
		}
		err = m.tm.WriteNewItem(wiki.TypeSection, dir, id, origin, account, func() error {
			return os.Mkdir(abs, 0o755)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// hasSHA256 reports whether the file at p has the sha256; a file that cannot be read has not
func hasSHA256(p string, sha string) bool {
	got, err := wiki.FileSHA256(p)
	if err != nil {
		log.Printf("Unable to hash %s: %v", p, err)
		return false
	}
	return got == sha
}

// cleanDevice makes a device name plain text of at most 64 characters
func cleanDevice(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, ""))
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > maxDeviceLength {
		s = string([]rune(s)[:maxDeviceLength])
	}
	return s
}
