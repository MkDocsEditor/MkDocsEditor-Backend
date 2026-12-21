package reservations

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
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

// fileHashes are the hashes of files, taken before fsLock: hashing a large file under the lock
// would hold up every change of the tree (and DeleteItem waits for it while it holds the lock of
// the sync server). Under the lock a hash is reused while the file is the same file with the
// same size and modification time, as resourceVersionCheck of the API does.
type fileHashes map[string]hashedFile

type hashedFile struct {
	info os.FileInfo
	sha  string
}

// add hashes the regular file at abs; an error is left to the hash under the lock
func (h fileHashes) add(abs string) {
	info, err := os.Lstat(abs)
	if err != nil || !info.Mode().IsRegular() {
		return
	}
	sha, err := wiki.FileSHA256(abs)
	if err != nil {
		log.Printf("Unable to hash %s: %v", abs, err)
		return
	}
	h[abs] = hashedFile{info: info, sha: sha}
}

// hash returns the sha256 of the file at abs, whose current info is info: the one taken before
// the lock if the file did not change since, else hashed now
func (h fileHashes) hash(abs string, info os.FileInfo) (string, error) {
	if before, ok := h[abs]; ok && os.SameFile(before.info, info) && before.info.Size() == info.Size() &&
		before.info.ModTime().Equal(info.ModTime()) {
		return before.sha, nil
	}
	return wiki.FileSHA256(abs)
}

// hashReplace hashes, before fsLock, the files a replace of the file the client knew at
// requested may target
func (m *Manager) hashReplace(requested string) fileHashes {
	h := fileHashes{}
	for _, c := range m.replaceCandidates(requested) {
		h.add(c.abs)
	}
	return h
}

// errUnreadable is a file that cannot be hashed: the registration or the completion is tried
// again
var errUnreadable = errors.New("the file cannot be read")

// unreadable is the answer to a registration whose target file cannot be hashed. Nothing is
// stored: the client registers again.
func unreadable(it *Item) *Result {
	return &Result{ReservationID: it.ReservationID, State: StateRejected, Reason: ReasonInternal,
		Message: "the server cannot read the file to replace: register it again"}
}

// placeReplace decides a new registration of a replace. Caller holds fsLock.
func (m *Manager) placeReplace(r *Reservation, current *Reservation, it *Item, hashes fileHashes) (*Result, bool) {
	d, rej, err := m.decideReplace(it.Path, r.SHA256, r.Size, r.Base, r.ReservationID, hashes)
	if err != nil {
		log.Printf("Unable to check the file %s replaces: %v", it.Path, err)
		return unreadable(it), false
	}
	if rej != nil {
		return m.storeRejection(r, current, rej), d.created
	}
	r.Path, r.Outcome, r.KeptBoth = d.path, d.outcome, d.keptBoth
	r.Renamed = d.path != it.Path
	r.State, r.ItemID = StateRegistered, r.ReservationID
	if d.outcome == OutcomeReplace {
		// the registration joins the file it replaces
		r.ItemID = m.idAt(d.path)
	}
	if d.done {
		r.State, r.Received, r.ItemID = StateDone, r.Size, m.idAt(d.path)
	}
	res := m.store(r, current)
	if res.State != StateRejected && d.outcome != OutcomeReplace {
		metrics.ReservationRenames.WithLabelValues("registration").Inc()
	}
	return res, d.created
}

// decideReplace decides a replace of the file the client knew at requested: where it is now
// (also after a move), and whether it still has the base version. The file at the path comes
// first; when it has another version, a file the path was moved to that has the base or the new
// version is the target. When neither has, the new version is kept next to the file the path
// was moved to, if there is one: the file at the path may be an unrelated one. A file that
// cannot be read is an error only when no other one decides. Caller holds fsLock.
func (m *Manager) decideReplace(requested string, sha string, size int64, base string, except string, hashes fileHashes) (replaceDecision, *rejection, error) {
	candidates := m.replaceCandidates(requested)
	if len(candidates) == 0 {
		// deleted: the new version at the old path
		d, rej := m.decidePath(requested, sha, size, except, 1, nil)
		return replaceDecision{path: d.path, outcome: OutcomeRecreated, done: d.done, created: d.created}, rej, nil
	}
	var unreadable error
	var current string
	for _, c := range candidates {
		var err error
		current, err = hashes.hash(c.abs, c.info)
		if err != nil {
			unreadable = fmt.Errorf("%w: %s: %v", errUnreadable, c.path, err)
			continue
		}
		switch current {
		case sha:
			return replaceDecision{path: c.path, outcome: OutcomeReplace, done: true}, nil, nil
		case base:
			return replaceDecision{path: c.path, outcome: OutcomeReplace}, nil, nil
		}
	}
	if unreadable != nil {
		return replaceDecision{}, nil, unreadable
	}
	// the last candidate: the file the path was moved to, else the file at the path
	kb := candidates[len(candidates)-1]
	d, rej := m.keepBoth(kb.path, current, kb.info, except, "", 0)
	return d, rej, nil
}

// keepBoth decides the path of a new version next to a file that has another version than the
// replaced one: the next free name (beet-2.jpg). Caller holds fsLock.
// sha and size are those of the new version: the same file at the next free name is no conflict.
func (m *Manager) keepBoth(target string, current string, info os.FileInfo, except string, sha string, size int64) (replaceDecision, *rejection) {
	kb := &KeptBoth{ID: m.idAt(target), Path: target, SHA256: current, Size: info.Size(), ModTime: info.ModTime().UTC()}
	d, rej := m.decidePath(target, sha, size, except, 2, nil)
	return replaceDecision{path: d.path, outcome: OutcomeKeptBoth, done: d.done, created: d.created, keptBoth: kb}, rej
}

// replaceCandidate is a file a replace may target
type replaceCandidate struct {
	path string
	abs  string
	info os.FileInfo
}

// replaceCandidates returns the files a replace of the file a client knew at requested may
// target: the file at the path, and the file the path was moved to
func (m *Manager) replaceCandidates(requested string) []replaceCandidate {
	var out []replaceCandidate
	if c, ok := m.resourceFile(requested); ok {
		out = append(out, c)
	}
	if item, ok := m.sync.MovedFrom(requested); ok && item.Type == wiki.TypeResource {
		if c, ok := m.resourceFile(item.Path); ok {
			out = append(out, c)
		}
	}
	return out
}

// resourceFile returns the file of a resource of the tree
func (m *Manager) resourceFile(rel string) (replaceCandidate, bool) {
	if m.tm.ResourceAt(rel) == nil {
		return replaceCandidate{}, false
	}
	abs, err := m.abs(rel)
	if err != nil {
		return replaceCandidate{}, false
	}
	info, err := os.Lstat(abs)
	if err != nil || !info.Mode().IsRegular() {
		return replaceCandidate{}, false
	}
	return replaceCandidate{path: rel, abs: abs, info: info}, true
}

// replacePath checks a replace again at completion, under the tree lock: the file still has the
// base version (it is overwritten at its path), the new version is there already (done), it has
// another version (keep both), or it is gone (brought back). It updates the outcome of r. An
// error is a file that cannot be read: the completion is tried again. Caller holds fsLock.
func (m *Manager) replacePath(r *Reservation, hashes fileHashes) (target string, done bool, created bool, rej *rejection, err error) {
	abs, err := m.abs(r.Path)
	if err != nil {
		return "", false, false, reject(ReasonInvalidName, "%v", err), nil
	}
	info, err := os.Lstat(abs)
	switch {
	case err == nil && info.Mode().IsRegular():
		current, err := hashes.hash(abs, info)
		if err != nil {
			return "", false, false, nil, fmt.Errorf("%w: %s: %v", errUnreadable, r.Path, err)
		}
		switch current {
		case r.SHA256:
			return r.Path, true, false, nil, nil
		case r.Base:
			return r.Path, false, false, nil, nil
		default:
			d, rej := m.keepBoth(r.Path, current, info, r.ReservationID, r.SHA256, r.Size)
			if rej != nil {
				return "", false, d.created, rej, nil
			}
			r.Outcome, r.KeptBoth, r.ItemID = OutcomeKeptBoth, d.keptBoth, r.ReservationID
			// the copy of an earlier try of this completion may be there already
			target, done, rej, err := m.completionJoin(r, d.path)
			return target, done || d.done, d.created, rej, err
		}
	case err == nil || errors.Is(err, fs.ErrNotExist):
		// deleted during the upload, or something else is there now: brought back, at the next
		// free name if the path is taken. A replace held no path, so another registration may
		// hold it by now.
		r.Outcome, r.ItemID = OutcomeRecreated, r.ReservationID
		if m.blocks(r.Path, r.ReservationID) {
			d, rej := m.decidePath(r.Path, r.SHA256, r.Size, r.ReservationID, 2, nil)
			if rej != nil {
				return "", false, d.created, rej, nil
			}
			target, done, rej, err := m.completionJoin(r, d.path)
			return target, done || d.done, d.created, rej, err
		}
		target, done, created, rej = m.completionPath(r)
		if rej == nil && !done {
			// the file of an earlier try of this completion may be there already
			target, done, rej, err = m.completionJoin(r, target)
		}
		return target, done, created, rej, err
	default:
		return "", false, false, reject(ReasonInvalidName, "%s cannot be read", r.Path), nil
	}
}
