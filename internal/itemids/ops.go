package itemids

import (
	"errors"
	"fmt"
	"log"
	"sort"
)

// BeginCreate announces a new item at relPath with the id (NewID for a new item), before it is
// written. origin is OriginServer or OriginReservation, accountID the account of a reservation.
// The caller holds the tree's fsLock.
func (r *Registry) BeginCreate(itemType string, relPath string, id string, origin string, accountID string) (*Op, error) {
	if id == "" || id == RootID {
		return nil, fmt.Errorf("invalid item id %q", id)
	}
	return r.begin(&Op{Kind: OpCreate, Type: itemType, ItemID: id, NewPath: relPath, Origin: origin, AccountID: accountID})
}

// BeginMove announces a move of the item at oldPath (with everything below it) to newPath,
// before the rename
func (r *Registry) BeginMove(itemType string, oldPath string, newPath string, accountID string) (*Op, error) {
	return r.begin(&Op{Kind: OpMove, Type: itemType, OldPath: oldPath, NewPath: newPath, AccountID: accountID})
}

// BeginDelete announces the removal of the item at relPath (with everything below it)
func (r *Registry) BeginDelete(itemType string, relPath string) (*Op, error) {
	return r.begin(&Op{Kind: OpDelete, Type: itemType, OldPath: relPath})
}

func (r *Registry) begin(op *Op) (*Op, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if op.Kind == OpCreate {
		// an id is created once: a known id, live, missing or deleted, belongs to its item, and
		// so does the id of a create that is still running. Checked under mu, so two creates of
		// the same id cannot both pass.
		if r.existsLocked(op.ItemID) || r.createRunningLocked(op.ItemID) {
			return nil, fmt.Errorf("%w: %s", ErrIDExists, op.ItemID)
		}
	}
	op.created = r.now()
	res, err := r.db.Exec("INSERT INTO pending_ops (kind, type, id, old_path, new_path, account_id, origin, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
		op.Kind, op.Type, op.ItemID, op.OldPath, op.NewPath, op.AccountID, op.Origin, op.created.UnixMilli())
	if err != nil {
		countWriteError()
		return nil, fmt.Errorf("unable to write the item registry: %w", err)
	}
	if op.id, err = res.LastInsertId(); err != nil {
		return nil, err
	}
	r.ops[op.id] = op
	return op, nil
}

// createRunningLocked reports whether a create of the id has begun and not ended. Caller holds
// mu.
func (r *Registry) createRunningLocked(id string) bool {
	for _, op := range r.ops {
		if op.Kind == OpCreate && op.ItemID == id && !op.ended {
			return true
		}
	}
	return false
}

// Apply records the effect of an operation now, if no build did yet. The operation stays
// pending until Done or Cancel: a later step may still fail and be undone.
func (r *Registry) Apply(op *Op) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if op.ended {
		return errors.New("the operation has ended")
	}
	if !op.applied {
		r.applyLocked(op)
	}
	if len(r.pending) > 0 || len(r.pendingHistory) > 0 || len(r.opStates) > 0 {
		if err := r.writeLocked(); err != nil {
			countWriteError()
			return fmt.Errorf("unable to write the item registry: %w", err)
		}
		r.clearPendingLocked()
	}
	return nil
}

// Finish is Apply and Done: the operation succeeded
func (r *Registry) Finish(op *Op) error {
	err := r.Apply(op)
	if err != nil {
		r.Cancel(op)
		return err
	}
	r.Done(op)
	return nil
}

// Done ends an operation that succeeded
func (r *Registry) Done(op *Op) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.removeOpLocked(op)
	r.flushLocked()
}

// Cancel ends an operation that failed: an applied effect is reverted (rows back to their old
// paths, the history rows of the op deleted, a created item a tombstone or the row it took over
// as it was)
func (r *Registry) Cancel(op *Op) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if op.ended {
		return
	}
	if op.applied {
		r.revertLocked(op)
	} else {
		// history rows recorded before it was applied
		r.dropPendingHistoryLocked(op.id)
	}
	r.removeOpLocked(op)
	r.flushLocked()
}

// dropPendingHistoryLocked forgets the unwritten history rows of an op. Caller holds mu.
func (r *Registry) dropPendingHistoryLocked(opID int64) {
	kept := r.pendingHistory[:0]
	for _, h := range r.pendingHistory {
		if h.opID != opID {
			kept = append(kept, h)
		}
	}
	r.pendingHistory = kept
}

// clearPendingLocked forgets what was written. Caller holds mu.
func (r *Registry) clearPendingLocked() {
	r.pending = map[string]*row{}
	r.pendingHistory = nil
	r.dropHistory = nil
	r.opStates = map[int64]*Op{}
	r.dropOps = nil
}

// removeOpLocked ends an operation; its row in pending_ops is deleted with the next write of
// the rows. Caller holds mu.
func (r *Registry) removeOpLocked(op *Op) {
	if op.ended {
		return
	}
	op.ended = true
	delete(r.ops, op.id)
	delete(r.opStates, op.id)
	r.dropOps = append(r.dropOps, op.id)
}

// markAppliedLocked notes that an operation was applied; the flag is written with the rows.
// Caller holds mu.
func (r *Registry) markAppliedLocked(op *Op) {
	op.applied = true
	r.opStates[op.id] = op
}

// applyLocked records the effect of an operation in memory. Caller holds mu.
func (r *Registry) applyLocked(op *Op) {
	now := r.now().UnixMilli()
	switch op.Kind {
	case OpCreate:
		w := r.knownRowLocked(op.ItemID)
		if w == nil {
			w = &row{id: op.ItemID, typ: op.Type, origin: op.Origin, accountID: op.AccountID, createdAt: now}
			op.madeRow = true
			countCreated(op.Origin)
		} else if r.atPath[w.path] == w {
			// the op's own row, applied again at the start
			delete(r.atPath, w.path)
		}
		w.path = op.NewPath
		r.setLiveLocked(w, now)
	case OpMove:
		var moved []*row
		for _, w := range r.rows {
			if w.state == StateLive && IsInside(w.path, op.OldPath) {
				moved = append(moved, w)
			}
		}
		// parents first, so the history reads in order
		sort.Slice(moved, func(i, j int) bool { return moved[i].path < moved[j].path })
		for _, w := range moved {
			if r.atPath[w.path] == w {
				delete(r.atPath, w.path)
			}
		}
		op.moved = op.moved[:0]
		for _, w := range moved {
			to, _ := movePath(w.path, op.OldPath, op.NewPath)
			op.moved = append(op.moved, movedRow{id: w.id, from: w.path, to: to})
			r.pendingHistory = append(r.pendingHistory, historyRow{id: w.id, typ: w.typ, oldPath: w.path, newPath: to,
				time: now, accountID: op.AccountID, cause: CauseMove, opID: op.id})
			w.path = to
			r.setLiveLocked(w, now)
		}
	case OpDelete:
		for _, w := range r.rows {
			if IsInside(w.path, op.OldPath) {
				r.tombstoneLocked(w, now)
			}
		}
	}
	r.markAppliedLocked(op)
}

// revertLocked undoes an applied operation in memory. Caller holds mu.
func (r *Registry) revertLocked(op *Op) {
	now := r.now().UnixMilli()
	switch op.Kind {
	case OpCreate:
		if w := r.rows[op.ItemID]; w != nil && op.madeRow {
			r.tombstoneLocked(w, now)
		}
	case OpMove:
		moved := op.moved
		if moved == nil {
			moved = r.movedByOpLocked(op.id)
		}
		for _, m := range moved {
			if w := r.rows[m.id]; w != nil && w.path == m.to && r.atPath[w.path] == w {
				delete(r.atPath, w.path)
			}
		}
		for _, m := range moved {
			if w := r.rows[m.id]; w != nil && w.path == m.to {
				w.path = m.from
				r.setLiveLocked(w, now)
			}
		}
		r.dropPendingHistoryLocked(op.id)
		r.dropHistory = append(r.dropHistory, op.id)
	case OpDelete:
		// nothing to undo: a path that comes back gets its id back by rule 4.5
	}
	op.applied = false
	r.opStates[op.id] = op
}

// movedByOpLocked reads the rows an applied move changed from its history rows. Caller holds mu.
func (r *Registry) movedByOpLocked(opID int64) []movedRow {
	var out []movedRow
	for _, h := range r.pendingHistory {
		if h.opID == opID {
			out = append(out, movedRow{id: h.id, from: h.oldPath, to: h.newPath})
		}
	}
	rows, err := r.db.Query("SELECT id, old_path, new_path FROM path_history WHERE op_id = ?", opID)
	if err != nil {
		log.Printf("Unable to read the moves of the operation %d: %v", opID, err)
		return out
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var m movedRow
		if err = rows.Scan(&m.id, &m.from, &m.to); err != nil {
			log.Printf("Unable to read the moves of the operation %d: %v", opID, err)
			return out
		}
		out = append(out, m)
	}
	if err = rows.Err(); err != nil {
		log.Printf("Unable to read the moves of the operation %d: %v", opID, err)
	}
	return out
}

// RecordMove adds a path history row to an applied move, for an item that moves along without
// being in the registry yet: a file on its way to a moved folder. It is reverted with the move.
func (r *Registry) RecordMove(op *Op, itemType string, id string, oldPath string, newPath string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if id == "" || op.ended {
		return
	}
	r.pendingHistory = append(r.pendingHistory, historyRow{id: id, typ: itemType, oldPath: oldPath, newPath: newPath,
		time: r.now().UnixMilli(), accountID: op.AccountID, cause: CauseMove, opID: op.id})
}

// effectOn reports whether the effect of an operation is on disk, by the entries of a build
func (op *Op) effectOn(byPath map[string]Entry) bool {
	at := func(p string) bool {
		e, ok := byPath[p]
		return ok && e.Type == op.Type
	}
	switch op.Kind {
	case OpCreate:
		return at(op.NewPath)
	case OpMove:
		return !at(op.OldPath) && at(op.NewPath)
	case OpDelete:
		return !at(op.OldPath)
	}
	return false
}
