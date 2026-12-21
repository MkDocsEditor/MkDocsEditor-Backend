package collab

import (
	"errors"
	"fmt"
	"math"
)

// A scan of an incoming sync message (https://automerge.org/automerge-binary-format-spec/, and
// sync.rs of Automerge 0.5) before automerge decodes and applies it. A change of a few kilobytes
// can hold millions of operations; applying it takes as long as loading a document of them. The
// scan counts the operations and changes of every change chunk in the message, see docscan.go.

// syncMessageType is the first byte of a sync message of Automerge 0.5
const syncMessageType = 0x42

// Bounds of the bloom filter of a sync message; Automerge writes one have with 10 bits per entry
// and 7 probes
const (
	maxSyncHaves         = 1
	maxBloomProbes       = 10
	maxBloomBitsPerEntry = 10
)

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
	// Automerge writes at most one have. Its bloom filter is checked here: Automerge 0.5
	// takes the number of probes from the message and allocates and computes that many for
	// every change since the last sync, so a message of 46 bytes could take hours.
	haves := r.count()
	if r.err == nil && haves > maxSyncHaves {
		return nil, fmt.Errorf("more than %d haves", maxSyncHaves)
	}
	for range haves {
		r.skipHashes() // last sync
		bloom := r.bytes(r.length())
		if r.err != nil {
			return nil, r.err
		}
		if err := checkBloom(bloom); err != nil {
			return nil, err
		}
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

// checkBloom checks the bloom filter of a have: its number of entries, bits per entry and
// probes, then its bits. Automerge writes 10 bits per entry and 7 probes; empty is no filter.
func checkBloom(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	r := &reader{b: b}
	entries, bits, probes := r.uleb(), r.uleb(), r.uleb()
	if r.err != nil {
		return r.err
	}
	if probes > maxBloomProbes || bits > maxBloomBitsPerEntry {
		return fmt.Errorf("a bloom filter with %d probes and %d bits per entry", probes, bits)
	}
	// entries*bits cannot overflow: at most 2^32 times 10
	if entries > math.MaxUint32 || uint64(len(r.b[r.pos:])) != (entries*bits+7)/8 {
		return errors.New("a bloom filter whose bits do not match its entries")
	}
	return nil
}

// isScanLimit reports whether a scan stopped at a limit, not at malformed data
func isScanLimit(err error) bool {
	return errors.Is(err, errScanLimit)
}
