package reservations

import (
	"errors"
	"io/fs"
	"log"
	"os"
	"path"
	"strconv"
	"strings"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/metrics"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
)

// Pages and folders created offline, see docs/offline-resources.md sections 6 and 7. Both are
// created at registration and are done at once.

// existingFor returns the stored reservation of an item, and the answer when the item is decided
// by it already: another account's id, or a page or folder that is done. Caller holds fsLock.
func (m *Manager) existingFor(accountID string, it *Item, p *prepared) (*Reservation, *Result) {
	m.mu.Lock()
	current := m.items[it.ReservationID]
	m.mu.Unlock()
	if current == nil {
		if p.repeated {
			// its row was removed since prepare, which left out the checks of a new registration
			return nil, internalResult(it.ReservationID)
		}
		return nil, nil
	}
	if current.AccountID != accountID {
		return current, &Result{ReservationID: it.ReservationID, State: StateRejected, Reason: ReasonForeignReservation,
			Message: "the reservation id belongs to another account"}
	}
	if current.Type != it.Type {
		return current, &Result{ReservationID: it.ReservationID, State: StateRejected, Reason: ReasonChanged,
			Message: "the reservation id was registered for another type of item: register with a new reservationId"}
	}
	if current.State == StateDone {
		return current, m.repeatDone(current, p)
	}
	return current, nil
}

// placeSection creates a folder, or merges with the folder that is there. Caller holds fsLock.
func (m *Manager) placeSection(accountID string, device string, it *Item, p *prepared) (*Result, bool) {
	current, answer := m.existingFor(accountID, it, p)
	if answer != nil {
		return answer, false
	}
	now := m.now().UTC()
	r := &Reservation{ReservationID: it.ReservationID, AccountID: accountID, Type: it.Type, RequestedPath: it.Path,
		Device: device, CreatedAt: now, UpdatedAt: now}
	if current != nil {
		r.CreatedAt = current.CreatedAt
	}
	if quota := m.checkPages(accountID, current, it); quota != nil {
		return quota, false
	}
	if p.rejected != nil {
		return m.storeRejection(r, current, p.rejected), false
	}
	join, rej := m.checkID(accountID, it.Type, it.ReservationID)
	if rej != nil {
		return m.storeRejection(r, current, rej), false
	}
	if join != "" {
		// the folder of an earlier try is there, maybe moved since
		r.Path, r.State, r.Renamed, r.ItemID = join, StateDone, join != it.Path, it.ReservationID
		return m.store(r, current), false
	}
	folder, created, rej := m.decideFolder(m.mapAccountFolders(accountID, it.Path), it.ReservationID, accountID)
	if rej != nil {
		return m.storeRejection(r, current, rej), created
	}
	r.Path, r.State, r.Renamed = folder, StateDone, folder != it.Path
	r.ItemID = it.ReservationID
	if !created {
		// the folders merge: the registration joins the folder that is there
		r.ItemID = m.idAt(folder)
	}
	res := m.store(r, current)
	res.Created = created && res.State == StateDone
	if res.State == StateDone && r.Renamed {
		metrics.ReservationRenames.WithLabelValues("registration").Inc()
	}
	return res, created
}

// decideFolder decides the path of a folder: the requested folder mapped through the path
// history, missing parents created. A folder that is there is the folder (they merge); a file or
// a file on its way at the path gives the next free name (neu-2). created is true when the folder
// was created: it gets the id except, the reservation id of the account. Caller holds fsLock.
func (m *Manager) decideFolder(requested string, except string, accountID string) (string, bool, *rejection) {
	if _, rej := validatePath(requested); rej != nil {
		return "", false, rej
	}
	rel := m.mapMovedFolder(requested)
	blocked := m.tm.BlockedPaths()
	if isBlocked(blocked, rel) {
		return "", false, reject(ReasonBlocked, "%s is excluded from the wiki", rel)
	}
	dir, name := path.Split(rel)
	dir = strings.TrimSuffix(dir, "/")
	missing, rej := m.checkParents(dir, except)
	if rej != nil {
		return "", false, rej
	}
	for i := 1; i <= maxFreeNameAttempts; i++ {
		candidate := name
		if i > 1 {
			candidate = name + "-" + strconv.Itoa(i)
		}
		p := path.Join(dir, candidate)
		if isBlocked(blocked, p) || m.reservedBy(p, except) {
			continue
		}
		if !missing {
			abs, err := m.abs(p)
			if err != nil {
				return "", false, reject(ReasonInvalidName, "%v", err)
			}
			info, err := os.Lstat(abs)
			switch {
			case err == nil && info.IsDir():
				// the folders merge
				return p, false, nil
			case err == nil:
				// a file, or a symbolic link
				continue
			case !errors.Is(err, fs.ErrNotExist):
				log.Printf("Unable to check %s: %v", p, err)
				continue
			}
		}
		if err := m.mkdirAll(p, except, accountID); err != nil {
			log.Printf("Unable to create the folder %s: %v", p, err)
			return "", false, reject(ReasonInvalidName, "the folder %s cannot be created", p)
		}
		return p, true, nil
	}
	return "", false, reject(ReasonInvalidName, "no free name for %s", rel)
}

// mapAccountFolders maps a path through the folders of the account that the server renamed:
// every later item under the requested folder path goes into the folder it became, see
// docs/offline-resources.md section 6
func (m *Manager) mapAccountFolders(accountID string, p string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	best := ""
	target := ""
	for _, r := range m.items {
		if r.AccountID != accountID || r.Type != wiki.TypeSection || r.State != StateDone || r.Path == r.RequestedPath {
			continue
		}
		if wiki.IsInside(p, r.RequestedPath) && len(r.RequestedPath) > len(best) {
			best, target = r.RequestedPath, r.Path
		}
	}
	if best == "" {
		return p
	}
	if mapped, ok := wiki.MovePath(p, best, target); ok {
		return mapped
	}
	return p
}

// storeAdopted stores the registration of an adopted page. When the row cannot be saved, the
// answer is still the page: a repeated registration finds it by its state.
func (m *Manager) storeAdopted(r *Reservation, current *Reservation) *Result {
	res := m.store(r, current)
	if res.State == StateRejected && res.Reason == ReasonInternal {
		log.Printf("The page %s was adopted, but its registration %s was not stored", r.Path, r.ReservationID)
		res = m.lockedResult(r)
	}
	return res
}

// placePage adopts a page a client created offline, see docs/offline-resources.md section 7.
// Caller holds the lock of the sync server and fsLock.
func (m *Manager) placePage(accountID string, device string, it *Item, p *prepared) (*Result, bool) {
	current, answer := m.existingFor(accountID, it, p)
	if answer != nil {
		return answer, false
	}
	now := m.now().UTC()
	r := &Reservation{ReservationID: it.ReservationID, AccountID: accountID, Type: it.Type, RequestedPath: it.Path,
		Device: device, Documents: p.documents, CreatedAt: now, UpdatedAt: now}
	if current != nil {
		r.CreatedAt = current.CreatedAt
	}
	if m.sync.UUIDExists(it.ReservationID) {
		// adopted before for this account: its answer was lost, or its row was not stored
		a, ok, err := m.sync.RecoverAdoptionLocked(it.ReservationID, accountID)
		if err != nil {
			log.Printf("Unable to recover the adopted page %s: %v", it.ReservationID, err)
			return &Result{ReservationID: it.ReservationID, State: StateRejected, Reason: ReasonInternal,
				Message: "the server cannot store the page: register it again"}, false
		}
		if ok && a.Deleted {
			return &Result{ReservationID: it.ReservationID, State: StateRejected, Reason: ReasonPageDeleted,
				Message: "the page was created and deleted since: register it with a new reservationId to create it again"}, false
		}
		if ok {
			r.Path, r.State, r.Renamed, r.Epoch, r.Heads = a.Path, StateDone, a.Path != it.Path, a.Epoch, a.Heads
			// the id of the page that is there; "" lets the answer look it up
			r.ItemID = m.idAt(a.Path)
			res := m.storeAdopted(r, current)
			res.Created, res.Recovered = a.Written, true
			return res, a.Written
		}
		if quota := m.checkPages(accountID, current, it); quota != nil {
			return quota, false
		}
		return m.storeRejection(r, current, reject(ReasonIDExists,
			"a page with the uuid %s exists or existed: register with a new reservationId", it.ReservationID)), false
	}
	if quota := m.checkPages(accountID, current, it); quota != nil {
		return quota, false
	}
	// a page of an earlier try has its state, which the recovery above finds: any row here is
	// someone else's
	if join, rej := m.checkID(accountID, it.Type, it.ReservationID); rej != nil || join != "" {
		if rej == nil {
			rej = reject(ReasonIDExists, "an item with the id %s exists or existed: register with a new reservationId", it.ReservationID)
		}
		return m.storeRejection(r, current, rej), false
	}
	if p.rejected != nil {
		return m.storeRejection(r, current, p.rejected), false
	}
	decision, rej := m.decidePath(m.mapAccountFolders(accountID, it.Path), "", 0, it.ReservationID, 1, m.sync.PageBusyLocked)
	if rej != nil {
		return m.storeRejection(r, current, rej), decision.created
	}
	// the page's id is its reservation id, like the uuid of its state
	epoch, err := m.sync.AdoptLocked(p.client, it.ReservationID, decision.path, accountID, it.ReservationID)
	if err != nil {
		log.Printf("Unable to adopt the page %s: %v", decision.path, err)
		return &Result{ReservationID: it.ReservationID, State: StateRejected, Reason: ReasonInternal,
			Message: "the server cannot store the page: register it again"}, decision.created
	}
	r.Path, r.State, r.Renamed, r.ItemID = decision.path, StateDone, decision.path != it.Path, it.ReservationID
	r.Epoch, r.Heads = epoch, p.client.Heads
	res := m.storeAdopted(r, current)
	res.Created = true
	if r.Renamed {
		metrics.ReservationRenames.WithLabelValues("registration").Inc()
	}
	return res, true
}
