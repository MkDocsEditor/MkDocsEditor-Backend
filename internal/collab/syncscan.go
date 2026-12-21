package collab

import (
	"errors"
	"fmt"
)

// A scan of an incoming sync message (https://automerge.org/automerge-binary-format-spec/, and
// sync.rs of Automerge 0.5) before automerge decodes and applies it. A change of a few kilobytes
// can hold millions of operations; applying it takes as long as loading a document of them. The
// scan counts the operations and changes of every change chunk in the message, see docscan.go.

// syncMessageType is the first byte of a sync message of Automerge 0.5
const syncMessageType = 0x42

// Limits of one sync message from a client. A message carries the changes the server does not
// have yet: some keystrokes while online, a page's offline edits after a reconnect. A million
// operations is twice what typing the largest page an offline client may create takes.
var (
	maxSyncMessageOps      int64 = 1_000_000
	maxSyncMessageChanges  int64 = 100_000
	maxSyncMessageActors   int64 = 64
	maxSyncMessageInflated int64 = 16 << 20
	// heavySyncMessageOps is the number of operations above which a message waits for a slot
	// of loadSlots before it is decoded and applied
	heavySyncMessageOps int64 = 10_000
)

var errSyncMessageTooLarge = errors.New("the sync message is too large")

// syncMessageLimits are the limits of a sync message from a client
func syncMessageLimits() docLimits {
	return docLimits{ops: maxSyncMessageOps, changes: maxSyncMessageChanges, actors: maxSyncMessageActors,
		inflated: maxSyncMessageInflated}
}

// scanSyncMessage counts the operations and changes of a sync message within the limits. An
// error wraps errSyncMessageTooLarge when the message is above a limit, else the message is
// malformed.
func scanSyncMessage(data []byte, lim docLimits) (*docCounts, error) {
	r := &reader{b: data}
	if t := r.byte(); r.err == nil && t != syncMessageType {
		return nil, fmt.Errorf("unknown sync message type 0x%02x", t)
	}
	r.skipHashes() // heads
	r.skipHashes() // need
	haves := r.count()
	if r.err == nil && haves > r.remaining() {
		r.err = errTruncated
	}
	for range haves {
		r.skipHashes()      // last sync
		r.bytes(r.length()) // bloom filter
	}
	changes := r.count()
	if r.err != nil {
		return nil, r.err
	}
	if int64(changes) > lim.changes {
		return nil, fmt.Errorf("%w: more than %d changes", errSyncMessageTooLarge, lim.changes)
	}
	s := &docScan{lim: lim}
	for range changes {
		chunk := r.bytes(r.length())
		if r.err != nil {
			return &s.counts, r.err
		}
		if len(chunk) < 9 || chunk[8] != chunkChange && chunk[8] != chunkCompressed {
			return &s.counts, errors.New("a change of the sync message is no change chunk")
		}
		rest, err := s.chunk(chunk)
		if err != nil {
			if isScanLimit(err) {
				err = fmt.Errorf("%w: %v", errSyncMessageTooLarge, err)
			}
			return &s.counts, err
		}
		if len(rest) > 0 {
			return &s.counts, errors.New("a change of the sync message has bytes after its chunk")
		}
	}
	return &s.counts, nil
}

// isScanLimit reports whether a scan stopped at a limit, not at malformed data
func isScanLimit(err error) bool {
	return errors.Is(err, errScanLimit)
}
