package itemids

import (
	"log"
	"sort"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/metrics"
)

// Reconcile compares the items of a tree build with the registry and returns the id of every
// path, see docs/stable-ids.md section 5:
//
//  1. the operations of the server: applied when their effect is on disk; the first call after
//     the start applies or drops all of them;
//  2. the same path and type: the row's id, a missing row becomes live again;
//  3. live rows without an entry become missing;
//  4. a new entry whose path held a deleted item of the same type gets that id back (rule 4.5);
//  5. the remaining new entries get new ids;
//  6. missing rows become deleted after MissingGrace.
//
// Matching moves made outside the server (rules 4.1 to 4.4) is not done yet: such a move gives
// new ids.
func (r *Registry) Reconcile(entries []Entry) map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	nowTime := r.now()
	now := nowTime.UnixMilli()

	byPath := make(map[string]Entry, len(entries))
	for _, e := range entries {
		byPath[e.Path] = e
	}

	// 1. operations of the server, oldest first
	ops := make([]*Op, 0, len(r.ops))
	for _, op := range r.ops {
		ops = append(ops, op)
	}
	sort.Slice(ops, func(i, j int) bool { return ops[i].id < ops[j].id })
	startup := r.startup
	r.startup = false
	for _, op := range ops {
		effect := op.effectOn(byPath)
		if startup {
			if effect {
				if !op.applied {
					r.applyLocked(op)
				}
				if op.Kind == OpMove {
					r.startupMoves = append(r.startupMoves, Move{Type: op.Type, OldPath: op.OldPath, NewPath: op.NewPath})
				}
				log.Printf("Applied the interrupted %s of %s%s at the start", op.Kind, op.OldPath, arrow(op))
			} else {
				if op.applied {
					r.revertLocked(op)
				}
				log.Printf("Dropped the interrupted %s of %s%s at the start: it did not happen", op.Kind, op.OldPath, arrow(op))
			}
			r.removeOpLocked(op)
			continue
		}
		if effect && !op.applied {
			r.applyLocked(op)
		}
		if op.expired(nowTime) {
			if op.applied || effect {
				// the operation hangs: its effect stays
				log.Printf("Dropping the %s of %s%s from the item registry: it is older than %v", op.Kind, op.OldPath, arrow(op), OpLifetime)
			}
			r.removeOpLocked(op)
		}
	}

	ids := make(map[string]string, len(entries))
	var unmatched []Entry
	// 2. the same path and type
	for _, e := range entries {
		if e.Path == "" {
			ids[e.Path] = RootID
			continue
		}
		w := r.atPath[e.Path]
		switch {
		case w == nil:
			unmatched = append(unmatched, e)
		case w.typ != e.Type:
			// another kind of item took the path: the old one is gone
			r.tombstoneLocked(w, now)
			unmatched = append(unmatched, e)
		default:
			if w.state != StateLive {
				r.setLiveLocked(w, now)
			}
			ids[e.Path] = w.id
		}
	}
	if root := r.rows[RootID]; root == nil {
		w := &row{id: RootID, typ: TypeSection, path: "", origin: OriginLegacy}
		r.setLiveLocked(w, now)
	}

	// 3. vanished rows
	for _, w := range r.rows {
		if w.state != StateLive || w.id == RootID {
			continue
		}
		if e, ok := byPath[w.path]; !ok || e.Type != w.typ {
			w.state, w.missingSince = StateMissing, now
			r.markPending(w)
		}
	}

	// 4. rule 4.5: an item that came back at its path, parents first
	sort.Slice(unmatched, func(i, j int) bool { return unmatched[i].Path < unmatched[j].Path })
	for _, e := range unmatched {
		if w := r.deletedRowLocked(e.Type, e.Path); w != nil {
			r.setLiveLocked(w, now)
			ids[e.Path] = w.id
			continue
		}
		// 5. new items
		w := &row{id: NewID(), typ: e.Type, path: e.Path, origin: OriginExternal, createdAt: now}
		r.setLiveLocked(w, now)
		ids[e.Path] = w.id
		countCreated(OriginExternal)
	}

	// 6. missing rows become tombstones after the grace period
	for _, w := range r.rows {
		if w.state == StateMissing && now-w.missingSince > MissingGrace.Milliseconds() {
			r.tombstoneLocked(w, now)
		}
	}

	r.flushLocked()
	return ids
}

func arrow(op *Op) string {
	if op.Kind == OpCreate {
		return op.NewPath
	}
	if op.NewPath != "" {
		return " to " + op.NewPath
	}
	return ""
}

// countCreated counts a new id by origin
func countCreated(origin string) {
	metrics.ItemIDsCreated.WithLabelValues(origin).Inc()
}

// countWriteError counts a failed write of the registry
func countWriteError() {
	metrics.ItemRegistryWriteErrors.Inc()
}
