package reservations

import (
	"errors"
	"io/fs"
	"os"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/metrics"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
)

// Replacing a file offline: a new version of an existing file, see docs/offline-resources.md
// sections 12 and 14. The client names the version it replaced (base). The server checks it at
// registration and again under the tree lock at completion: the file still has the base
// version, so it is overwritten (and follows a move of the file); it has another version, so the
// new one is kept next to it (keep both, links stay on the other version); it is gone, so the
// new version brings it back at its old path.

// itemMode returns the mode and the base sha256 of an item
func itemMode(it *Item) (string, string) {
	if it.Mode == ModeReplace && it.Base != nil {
		return ModeReplace, it.Base.SHA256
	}
	return ModeCreate, ""
}

// existingMode returns the mode of a stored reservation
func existingMode(r *Reservation) string {
	if r.Mode == "" {
		return ModeCreate
	}
	return r.Mode
}

// replaceDecision is what a replace does
type replaceDecision struct {
	path    string
	outcome string
	// done is true when the new version is at the path already
	done bool
	// created is true when folders were created
	created  bool
	keptBoth *KeptBoth
}

// placeReplace decides a new registration of a replace. Caller holds fsLock.
func (m *Manager) placeReplace(r *Reservation, current *Reservation, it *Item) (*Result, bool) {
	d, rej := m.decideReplace(it.Path, r.SHA256, r.Size, r.Base, r.ReservationID)
	if rej != nil {
		return m.storeRejection(r, current, rej), d.created
	}
	r.Path, r.Outcome, r.KeptBoth = d.path, d.outcome, d.keptBoth
	r.Renamed = d.path != it.Path
	r.State = StateRegistered
	if d.done {
		r.State, r.Received = StateDone, r.Size
	}
	res := m.store(r, current)
	if res.State != StateRejected && d.outcome != OutcomeReplace {
		metrics.ReservationRenames.WithLabelValues("registration").Inc()
	}
	return res, d.created
}

// decideReplace decides a replace of the file the client knew at requested: where it is now
// (also after a move), and whether it still has the base version. Caller holds fsLock.
func (m *Manager) decideReplace(requested string, sha string, size int64, base string, except string) (replaceDecision, *rejection) {
	target, info := m.replaceTarget(requested)
	if target == "" {
		// deleted: the new version at the old path
		d, rej := m.decidePath(requested, sha, size, except, 1, nil)
		return replaceDecision{path: d.path, outcome: OutcomeRecreated, done: d.done, created: d.created}, rej
	}
	abs, err := m.abs(target)
	if err != nil {
		return replaceDecision{}, reject(ReasonInvalidName, "%v", err)
	}
	// this runs under fsLock, like the hash of a file of the same size in decidePath
	switch current := fileHash(abs); current {
	case sha:
		return replaceDecision{path: target, outcome: OutcomeReplace, done: true}, nil
	case base:
		return replaceDecision{path: target, outcome: OutcomeReplace}, nil
	default:
		return m.keepBoth(target, current, info, except)
	}
}

// keepBoth decides the path of a new version next to a file that has another version than the
// replaced one: the next free name (beet-2.jpg). Caller holds fsLock.
func (m *Manager) keepBoth(target string, current string, info os.FileInfo, except string) (replaceDecision, *rejection) {
	kb := &KeptBoth{ID: m.ID(target), Path: target, SHA256: current, Size: info.Size(), ModTime: info.ModTime().UTC()}
	d, rej := m.decidePath(target, "", 0, except, 2, nil)
	return replaceDecision{path: d.path, outcome: OutcomeKeptBoth, created: d.created, keptBoth: kb}, rej
}

// replaceTarget returns where the file a client knew at requested is now: there, or where it was
// moved; "" when it is gone. Caller holds fsLock.
func (m *Manager) replaceTarget(requested string) (string, os.FileInfo) {
	if info := m.resourceFile(requested); info != nil {
		return requested, info
	}
	if item, _, ok := m.sync.ResolveRedirect(m.ID(requested), ""); ok && item.Type == wiki.TypeResource {
		if info := m.resourceFile(item.Path); info != nil {
			return item.Path, info
		}
	}
	return "", nil
}

// resourceFile returns the file of a resource of the tree, nil if there is none
func (m *Manager) resourceFile(rel string) os.FileInfo {
	if m.tm.GetResource(m.ID(rel)) == nil {
		return nil
	}
	abs, err := m.abs(rel)
	if err != nil {
		return nil
	}
	info, err := os.Lstat(abs)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	return info
}

// replacePath checks a replace again at completion, under the tree lock: the file still has the
// base version (it is overwritten at its path), the new version is there already (done), it has
// another version (keep both), or it is gone (brought back). It updates the outcome of r. Caller
// holds fsLock.
func (m *Manager) replacePath(r *Reservation) (target string, done bool, created bool, rej *rejection) {
	abs, err := m.abs(r.Path)
	if err != nil {
		return "", false, false, reject(ReasonInvalidName, "%v", err)
	}
	info, err := os.Lstat(abs)
	switch {
	case err == nil && info.Mode().IsRegular():
		switch current := fileHash(abs); current {
		case r.SHA256:
			return r.Path, true, false, nil
		case r.Base:
			return r.Path, false, false, nil
		default:
			d, rej := m.keepBoth(r.Path, current, info, r.ReservationID)
			if rej != nil {
				return "", false, d.created, rej
			}
			r.Outcome, r.KeptBoth = OutcomeKeptBoth, d.keptBoth
			return d.path, false, d.created, nil
		}
	case err == nil || errors.Is(err, fs.ErrNotExist):
		// deleted during the upload, or something else is there now: brought back, at the next
		// free name if the path is taken
		r.Outcome = OutcomeRecreated
		return m.completionPath(r)
	default:
		return "", false, false, reject(ReasonInvalidName, "%s cannot be read", r.Path)
	}
}
