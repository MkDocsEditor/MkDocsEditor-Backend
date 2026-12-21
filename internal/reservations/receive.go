package reservations

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/itemids"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/metrics"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
)

// Range is the part of a file one PUT carries, from Content-Range
type Range struct {
	First int64
	Last  int64
	Total int64
}

var contentRangePattern = regexp.MustCompile(`^bytes (\d{1,18})-(\d{1,18})/(\d{1,18})$`)

// ParseContentRange parses "bytes <first>-<last>/<size>"
func ParseContentRange(h string) (*Range, error) {
	match := contentRangePattern.FindStringSubmatch(h)
	if match == nil {
		return nil, invalid("Content-Range must be bytes <first>-<last>/<size>")
	}
	var v [3]int64
	for i := range v {
		n, err := strconv.ParseInt(match[i+1], 10, 64)
		if err != nil {
			return nil, invalid("Content-Range must be bytes <first>-<last>/<size>")
		}
		v[i] = n
	}
	r := &Range{First: v[0], Last: v[1], Total: v[2]}
	if r.First > r.Last || r.Last >= r.Total {
		return nil, invalid("Content-Range must have first <= last < size")
	}
	return r, nil
}

// Upload is the answer of a PUT of file bytes
type Upload struct {
	Result
	// Completed is true when this request finished the file; a PUT after done is false
	Completed bool
	// Written is true when the file was written into the wiki (not when the same file was
	// there already)
	Written bool
	// RequestedPath is the path the client asked for, for the commit message
	RequestedPath string
	// Replaced is true when the file was overwritten with its new version (a replace)
	Replaced bool
}

// Receive stores the bytes of a registered file: the whole file (rng nil) or the chunk at the
// current offset. The last chunk is answered once the file is checked, written and in the tree.
// The bytes of a body that breaks off are kept, so the client resumes at Received. A read error
// of the body is returned wrapped.
func (m *Manager) Receive(accountID string, id string, rng *Range, body io.Reader) (*Upload, error) {
	if !ValidReservationID(id) {
		return nil, invalid("the reservation id must be a UUID in lowercase canonical form")
	}
	unlock := m.uploads.lock(id)
	defer unlock()
	r := m.get(id)
	if r == nil {
		return nil, &Error{Kind: KindNotFound, Message: "unknown reservation " + id}
	}
	if r.AccountID != accountID {
		return nil, foreignReservation()
	}
	if r.State == StateDone {
		res := m.lockedResult(r)
		res.Resource = m.tm.ResourceAt(res.Path)
		return &Upload{Result: *res, RequestedPath: r.RequestedPath}, nil
	}
	if !r.pending() {
		return nil, &Error{Kind: KindConflict, Reason: ConflictState, Received: 0,
			Message: "the registration is " + r.State + ": register the file again"}
	}
	if r.Received == r.Size {
		// a completion that failed before: the bytes are all there
		return m.complete(r)
	}

	first, last := int64(0), r.Size-1
	if rng != nil {
		if rng.Total != r.Size {
			return nil, &Error{Kind: KindConflict, Reason: ConflictSize, Received: r.Received,
				Message: fmt.Sprintf("the file was registered with %d bytes", r.Size)}
		}
		if rng.First != r.Received {
			return nil, &Error{Kind: KindConflict, Reason: ConflictOffset, Received: r.Received,
				Message: fmt.Sprintf("the server has %d bytes: continue there", r.Received)}
		}
		first, last = rng.First, rng.Last
	}

	n, tooLong, err := m.writeChunk(id, first, last-first+1, body)
	received := first + n
	updated, saveErr := m.setReceived(r, received)
	if n > 0 {
		metrics.ReservationBytesReceived.Add(float64(n))
		// others show the progress
		m.sync.ReservationsChanged()
	}
	if saveErr != nil {
		return nil, saveErr
	}
	if err != nil {
		return nil, err
	}
	if tooLong {
		return nil, &Error{Kind: KindConflict, Reason: ConflictSize, Received: received, Message: "the body is longer than its Content-Range or the registered size"}
	}
	if received < r.Size {
		res := m.lockedResult(updated)
		return &Upload{Result: *res, RequestedPath: r.RequestedPath}, nil
	}
	return m.complete(updated)
}

// writeChunk writes up to want bytes of body at offset first of the partial file. Bytes after
// first that the file had are dropped. tooLong is true when the body has more than want bytes.
func (m *Manager) writeChunk(id string, first int64, want int64, body io.Reader) (n int64, tooLong bool, err error) {
	part, err := m.partFile(id)
	if err != nil {
		return 0, false, err
	}
	f, err := os.OpenFile(part, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return 0, false, err
	}
	if err = f.Truncate(first); err == nil {
		_, err = f.Seek(first, io.SeekStart)
	}
	if err != nil {
		_ = f.Close()
		return 0, false, err
	}
	n, err = io.Copy(f, io.LimitReader(body, want))
	if err == nil && n == want {
		extra, _ := io.CopyN(io.Discard, body, 1)
		tooLong = extra > 0
	}
	if closeErr := f.Close(); err == nil && closeErr != nil {
		err = closeErr
	}
	if err != nil {
		err = fmt.Errorf("unable to receive the file: %w", err)
	}
	return n, tooLong, err
}

// setReceived stores the number of received bytes, unless the registration changed meanwhile
// (a new registration with other bytes): then the bytes are dropped
func (m *Manager) setReceived(r *Reservation, received int64) (*Reservation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur := m.items[r.ReservationID]
	if cur == nil || !cur.pending() || cur.SHA256 != r.SHA256 || cur.Size != r.Size {
		m.removePart(r.ReservationID)
		return nil, &Error{Kind: KindConflict, Reason: ConflictChanged, Message: "the registration changed during the upload: send the file again"}
	}
	c := cur.clone()
	c.Received = received
	c.State = StateRegistered
	if received > 0 {
		c.State = StateReceiving
	}
	c.UpdatedAt = m.now().UTC()
	if err := m.saveLocked(c); err != nil {
		return nil, err
	}
	return c.clone(), nil
}

// complete checks the sha256 of a received file and writes it into the wiki, under the tree
// lock: at its path, or at the next free name when something appeared there outside the server
func (m *Manager) complete(r *Reservation) (*Upload, error) {
	part, err := m.partFile(r.ReservationID)
	if err != nil {
		return nil, err
	}
	sha, err := wiki.FileSHA256(part)
	if err != nil {
		return nil, fmt.Errorf("unable to check the received file: %w", err)
	}
	if sha != r.SHA256 {
		m.removePart(r.ReservationID)
		if _, err := m.setReceived(r, 0); err != nil {
			return nil, err
		}
		metrics.ReservationRejections.WithLabelValues(ReasonHashMismatch).Inc()
		return nil, &Error{Kind: KindHashMismatch, Reason: ReasonHashMismatch, Message: "the file does not have the registered sha256: send it again from the start"}
	}

	// the file a replace overwrites is hashed before the lock
	hashes := fileHashes{}
	if r.Mode == ModeReplace && r.Outcome == OutcomeReplace {
		if abs, err := m.abs(r.Path); err == nil {
			hashes.add(abs)
		}
	}
	m.tm.LockFS()
	cur := m.get(r.ReservationID)
	if cur == nil || !cur.pending() {
		m.tm.UnlockFS()
		return nil, &Error{Kind: KindConflict, Reason: ConflictState, Message: "the registration ended during the upload"}
	}
	var target string
	var done, created bool
	var rej *rejection
	replace := cur.Mode == ModeReplace && cur.Outcome == OutcomeReplace
	if replace {
		target, done, created, rej, err = m.replacePath(cur, hashes)
		if err != nil {
			// the bytes stay: a retry of the last chunk completes it
			m.tm.UnlockFS()
			return nil, err
		}
		replace = cur.Outcome == OutcomeReplace
	} else {
		target, done, created, rej = m.completionPath(cur)
		if rej == nil && !done {
			// the id of the file may be in the registry: from an earlier try of this completion
			// whose store failed, or from someone else
			target, done, rej, err = m.completionJoin(cur, target)
			if err != nil {
				// the bytes stay: a retry of the last chunk completes it
				if created {
					m.tm.CreateItemTree()
				}
				m.tm.UnlockFS()
				return nil, err
			}
		}
	}
	if rej != nil {
		cur.State, cur.Reason, cur.Message, cur.Received, cur.UpdatedAt = StateRejected, rej.reason, rej.message, 0, m.now().UTC()
		m.mu.Lock()
		err := m.saveLocked(cur)
		m.mu.Unlock()
		if created {
			m.tm.CreateItemTree()
		}
		m.tm.UnlockFS()
		m.removePart(cur.ReservationID)
		m.sync.ReservationsChanged()
		metrics.ReservationRejections.WithLabelValues(rej.reason).Inc()
		if err != nil {
			return nil, err
		}
		return nil, &Error{Kind: KindConflict, Reason: rej.reason, Message: rej.message}
	}
	if !done {
		if !replace && cur.ItemID == "" {
			cur.ItemID = cur.ReservationID
		}
		if err := m.writeFile(cur, target); err != nil {
			if created {
				m.tm.CreateItemTree()
			}
			m.tm.UnlockFS()
			return nil, err
		}
	}
	movedAtCompletion := target != cur.Path
	// the file is in the tree before the path is released: a late fix in between must not take
	// a link to the path for the item that moved away from there
	m.tm.CreateItemTree()
	if done || replace {
		// the registration joins the file at the path
		if id := m.idAt(target); id != "" {
			cur.ItemID = id
		}
	}
	previous := cur.Path
	cur.Path, cur.State, cur.Received, cur.Renamed, cur.UpdatedAt = target, StateDone, cur.Size, target != cur.RequestedPath, m.now().UTC()
	m.mu.Lock()
	err = m.saveLocked(cur)
	var pages []string
	if err == nil {
		// links to the requested path and to the path of the registration get the final path
		pages = m.recordRenamesLocked(cur, previous)
	}
	res := m.result(cur)
	m.mu.Unlock()
	m.schedule(pages)
	res.Resource = m.tm.ResourceAt(res.Path)
	m.tm.UnlockFS()
	if err != nil {
		// the file is in the wiki: a retry finds it with the same sha256 and is done
		log.Printf("Unable to store the completion of reservation %s: %v", cur.ReservationID, err)
	}
	m.removePart(cur.ReservationID)
	m.sync.ReservationsChanged()
	metrics.ReservationCompletions.Inc()
	if movedAtCompletion {
		metrics.ReservationRenames.WithLabelValues("completion").Inc()
	}
	return &Upload{Result: *res, Completed: true, Written: !done, RequestedPath: cur.RequestedPath, Replaced: replace}, nil
}

// completionPath checks the path of a reservation again at completion, see
// docs/offline-resources.md section 6 "At completion". done is true when the same file is at the
// path already. Caller holds fsLock.
func (m *Manager) completionPath(r *Reservation) (target string, done bool, created bool, rej *rejection) {
	dir := path.Dir(r.Path)
	if dir == "." {
		dir = ""
	}
	missing, rej := m.checkParents(dir, r.ReservationID)
	if rej != nil {
		return "", false, false, rej
	}
	if missing {
		if err := m.mkdirAll(dir, "", ""); err != nil {
			log.Printf("Unable to create the folder %s: %v", dir, err)
			return "", false, false, reject(ReasonParentIsFile, "the folder %s cannot be created", dir)
		}
		return r.Path, false, true, nil
	}
	abs, err := m.abs(r.Path)
	if err != nil {
		return "", false, false, reject(ReasonInvalidName, "%v", err)
	}
	info, err := os.Lstat(abs)
	if errors.Is(err, fs.ErrNotExist) {
		return r.Path, false, false, nil
	}
	// only a file of the same size is hashed: this runs under fsLock
	if err == nil && info.Mode().IsRegular() && info.Size() == r.Size && hasSHA256(abs, r.SHA256) {
		return r.Path, true, false, nil
	}
	// a file appeared outside the server (an edit on disk, git pull): the next free name,
	// counted on from the name of the registration (beet-2.png becomes beet-3.png)
	name, first := nextNameOf(path.Base(r.RequestedPath), path.Base(r.Path))
	decision, rej := m.decidePath(path.Join(path.Dir(r.Path), name), "", 0, r.ReservationID, first, nil)
	if rej != nil {
		return "", false, false, rej
	}
	return decision.path, false, decision.created, nil
}

// nextNameOf returns the name to count from and the first number to try when the registered
// name is taken at completion: the requested name and the number after the one the
// registration got, or the registered name itself and 2 when it is no numbered requested name
func nextNameOf(requested string, registered string) (string, int) {
	if requested == registered {
		return requested, 2
	}
	stem, ext := splitName(requested)
	if n, ok := strings.CutPrefix(registered, stem+"-"); ok {
		if n, ok = strings.CutSuffix(n, ext); ok {
			if i, err := strconv.Atoi(n); err == nil && i >= 2 && strconv.Itoa(i) == n {
				return requested, i + 1
			}
		}
	}
	return registered, 2
}

// completionJoin checks the registry before a completion writes the file of r with its
// reservation id: a file an earlier try of this completion wrote (its store failed) is joined,
// done at its path; an id of someone else's item rejects it. An error is a registry that cannot
// be read: the completion is tried again. Caller holds fsLock.
func (m *Manager) completionJoin(r *Reservation, target string) (string, bool, *rejection, error) {
	join, rej := m.checkID(r.AccountID, wiki.TypeResource, r.ReservationID)
	switch {
	case rej != nil && rej.reason == ReasonInternal:
		return "", false, nil, errors.New(rej.message)
	case rej != nil:
		return "", false, rej, nil
	case join != "":
		return join, true, nil, nil
	}
	return target, false, nil, nil
}

// writeFile copies the received bytes to their path in the docs folder, atomically
func (m *Manager) writeFile(r *Reservation, target string) error {
	part, err := m.partFile(r.ReservationID)
	if err != nil {
		return err
	}
	dst, err := m.abs(target)
	if err != nil {
		return err
	}
	src, err := os.Open(part)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	write := func() error { return wiki.WriteFileDurable(dst, src) }
	if exists, err := wiki.FileExists(dst); err != nil {
		return err
	} else if exists {
		// a replace keeps the id of the file
		return write()
	}
	return m.tm.WriteNewItem(wiki.TypeResource, target, r.ItemID, itemids.OriginReservation, r.AccountID, write)
}
