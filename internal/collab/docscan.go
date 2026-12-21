package collab

import (
	"bytes"
	"compress/flate"
	"errors"
	"fmt"
	"io"
	"math"
)

// A scan of the saved Automerge format (https://automerge.org/automerge-binary-format-spec/)
// that bounds the work of loading a document before automerge.Load does it. The columns of the
// format are run-length encoded and may be deflated, so a state of a few kilobytes can hold
// millions of operations (insert 20 million characters, then delete them), and loading it takes
// minutes and gigabytes. The scan reads only the chunk headers and the run lengths of the
// columns: its cost is linear in the bytes it reads, the inflated bytes are capped.

// docLimits are the bounds of a scan
type docLimits struct {
	// ops is the most rows a column of operations may have, summed over all chunks
	ops int64
	// changes is the most changes
	changes int64
	// actors is the most actors a chunk may name
	actors int64
	// inflated is the most bytes of deflated columns and compressed changes, in total
	inflated int64
}

// docCounts is what a scan found
type docCounts struct {
	ops      int64
	changes  int64
	inflated int64
}

var chunkMagic = []byte{0x85, 0x6f, 0x4a, 0x83}

// Chunk types
const (
	chunkDocument   = 0
	chunkChange     = 1
	chunkCompressed = 2
)

// Column types: the low three bits of a column specification; bit 3 marks a deflated column
const (
	columnGroup     = 0
	columnActor     = 1
	columnULEB      = 2
	columnDelta     = 3
	columnBoolean   = 4
	columnString    = 5
	columnValueMeta = 6
	columnValueRaw  = 7
	columnDeflate   = 8
)

// Bounds of the scan itself, beyond docLimits: Automerge writes one document chunk, change
// chunks only for changes it could not apply yet, about 10 change and 15 operation columns
const (
	maxScanChunks          = 1024
	maxScanColumns         = 64
	maxScanDeflatedColumns = 4096
)

var errScanLimit = errors.New("limit exceeded")

// scanDocument checks the chunks of a saved document against the limits
func scanDocument(data []byte, lim docLimits) (*docCounts, error) {
	s := &docScan{lim: lim}
	for chunks := 0; len(data) > 0; chunks++ {
		if chunks == maxScanChunks {
			return &s.counts, fmt.Errorf("more than %d chunks: %w", maxScanChunks, errScanLimit)
		}
		rest, err := s.chunk(data)
		if err != nil {
			return &s.counts, err
		}
		data = rest
	}
	return &s.counts, nil
}

type docScan struct {
	lim    docLimits
	counts docCounts
	// inflater is reused for every deflated column
	inflater io.ReadCloser
	deflated int
	// authors are the actors of the change chunks, at most lim.actors
	authors map[string]struct{}
}

// chunk scans the chunk at the start of data and returns the bytes after it
func (s *docScan) chunk(data []byte) ([]byte, error) {
	r := &reader{b: data}
	magic := r.bytes(4)
	if r.err != nil || !bytes.Equal(magic, chunkMagic) {
		return nil, errors.New("not an Automerge chunk")
	}
	r.bytes(4) // checksum: automerge.Load checks it
	typ := r.byte()
	contents := r.bytes(r.length())
	if r.err != nil {
		return nil, r.err
	}
	rest := r.b[r.pos:]
	var err error
	switch typ {
	case chunkDocument:
		err = s.document(contents)
	case chunkChange:
		err = s.change(contents)
	case chunkCompressed:
		var inflated []byte
		if inflated, err = s.inflate(contents); err == nil {
			err = s.change(inflated)
		}
	default:
		err = fmt.Errorf("unknown chunk type %d", typ)
	}
	return rest, err
}

// document scans the contents of a document chunk
func (s *docScan) document(b []byte) error {
	r := &reader{b: b}
	if err := s.actors(r); err != nil {
		return err
	}
	r.skipHashes()
	changeColumns := r.columns()
	opColumns := r.columns()
	if r.err != nil {
		return r.err
	}
	changes, err := s.columnRows(r, changeColumns)
	if err != nil {
		return err
	}
	if s.counts.changes += changes; s.counts.changes > s.lim.changes {
		return fmt.Errorf("more than %d changes: %w", s.lim.changes, errScanLimit)
	}
	ops, err := s.columnRows(r, opColumns)
	if err != nil {
		return err
	}
	if s.counts.ops += ops; s.counts.ops > s.lim.ops {
		return fmt.Errorf("more than %d operations: %w", s.lim.ops, errScanLimit)
	}
	return nil
}

// change scans the contents of a change chunk
func (s *docScan) change(b []byte) error {
	r := &reader{b: b}
	r.skipHashes() // dependencies
	author := r.bytes(r.length())
	if r.err == nil {
		if s.authors == nil {
			s.authors = map[string]struct{}{}
		}
		if _, ok := s.authors[string(author)]; !ok {
			if int64(len(s.authors)) == s.lim.actors {
				return fmt.Errorf("changes of more than %d actors: %w", s.lim.actors, errScanLimit)
			}
			s.authors[string(author)] = struct{}{}
		}
	}
	r.uleb()            // seq
	r.uleb()            // start op
	r.sleb()            // time
	r.bytes(r.length()) // message
	if err := s.actors(r); err != nil {
		return err
	}
	opColumns := r.columns()
	if r.err != nil {
		return r.err
	}
	if s.counts.changes++; s.counts.changes > s.lim.changes {
		return fmt.Errorf("more than %d changes: %w", s.lim.changes, errScanLimit)
	}
	ops, err := s.columnRows(r, opColumns)
	if err != nil {
		return err
	}
	if s.counts.ops += ops; s.counts.ops > s.lim.ops {
		return fmt.Errorf("more than %d operations: %w", s.lim.ops, errScanLimit)
	}
	return nil
}

// actors skips a list of actor ids, at most lim.actors
func (s *docScan) actors(r *reader) error {
	n := r.count()
	if r.err != nil {
		return r.err
	}
	if int64(n) > s.lim.actors {
		return fmt.Errorf("more than %d actors: %w", s.lim.actors, errScanLimit)
	}
	for range n {
		r.bytes(r.length())
	}
	return r.err
}

// column is the specification and the length of a column
type column struct {
	spec   uint64
	length int
}

// columnRows reads the data of columns and returns the most rows a column has: an upper bound
// of the rows Automerge decodes
func (s *docScan) columnRows(r *reader, columns []column) (int64, error) {
	var most int64
	for _, c := range columns {
		data := r.bytes(c.length)
		if r.err != nil {
			return 0, r.err
		}
		if c.spec&columnDeflate != 0 {
			var err error
			if data, err = s.inflate(data); err != nil {
				return 0, err
			}
		}
		rows, err := countRows(data, int(c.spec&0x07), max(s.lim.ops, s.lim.changes))
		if err != nil {
			return 0, err
		}
		most = max(most, rows)
	}
	return most, nil
}

// inflate inflates deflated bytes within what is left of lim.inflated
func (s *docScan) inflate(data []byte) ([]byte, error) {
	if s.deflated++; s.deflated > maxScanDeflatedColumns {
		return nil, fmt.Errorf("more than %d deflated parts: %w", maxScanDeflatedColumns, errScanLimit)
	}
	if s.inflater == nil {
		s.inflater = flate.NewReader(bytes.NewReader(data))
	} else if err := s.inflater.(flate.Resetter).Reset(bytes.NewReader(data), nil); err != nil {
		return nil, err
	}
	left := s.lim.inflated - s.counts.inflated
	out, err := io.ReadAll(io.LimitReader(s.inflater, left+1))
	if err != nil {
		return nil, fmt.Errorf("a deflated column cannot be read: %w", err)
	}
	if s.counts.inflated += int64(len(out)); s.counts.inflated > s.lim.inflated {
		return nil, fmt.Errorf("more than %d bytes inflated: %w", s.lim.inflated, errScanLimit)
	}
	return out, nil
}

// countRows counts the rows of a column, up to limit
func countRows(data []byte, typ int, limit int64) (int64, error) {
	r := &reader{b: data}
	var rows int64
	add := func(n int64) error {
		if n > limit || rows+n > limit {
			return fmt.Errorf("a column has more than %d rows: %w", limit, errScanLimit)
		}
		rows += n
		return nil
	}
	switch typ {
	case columnValueRaw:
		// the values of the value metadata column, no rows of its own
		return 0, nil
	case columnBoolean:
		// alternating run lengths, starting with false
		for r.remaining() > 0 {
			n := r.count()
			if r.err != nil {
				return 0, r.err
			}
			if err := add(int64(n)); err != nil {
				return 0, err
			}
		}
		return rows, nil
	}
	// run-length encoding: n > 0 repeats the next value n times, n < 0 has -n values, 0 is a
	// run of nulls whose length follows
	value := func() {
		switch typ {
		case columnDelta:
			r.sleb()
		case columnString:
			r.bytes(r.length())
		default:
			r.uleb()
		}
	}
	for r.remaining() > 0 {
		n := r.sleb()
		if r.err != nil {
			return 0, r.err
		}
		switch {
		case n > 0:
			if err := add(n); err != nil {
				return 0, err
			}
			value()
		case n < 0:
			if n == math.MinInt64 {
				return 0, errors.New("invalid run length")
			}
			if err := add(-n); err != nil {
				return 0, err
			}
			for range -n {
				value()
				if r.err != nil {
					return 0, r.err
				}
			}
		default:
			nulls := r.count()
			if r.err != nil {
				return 0, r.err
			}
			if err := add(int64(nulls)); err != nil {
				return 0, err
			}
		}
		if r.err != nil {
			return 0, r.err
		}
	}
	return rows, nil
}

// reader reads the primitives of the format; the first error sticks
type reader struct {
	b   []byte
	pos int
	err error
}

var errTruncated = errors.New("truncated data")

func (r *reader) remaining() int {
	return len(r.b) - r.pos
}

func (r *reader) byte() byte {
	if r.err != nil {
		return 0
	}
	if r.remaining() < 1 {
		r.err = errTruncated
		return 0
	}
	c := r.b[r.pos]
	r.pos++
	return c
}

func (r *reader) bytes(n int) []byte {
	if r.err != nil {
		return nil
	}
	if n < 0 || n > r.remaining() {
		r.err = errTruncated
		return nil
	}
	out := r.b[r.pos : r.pos+n]
	r.pos += n
	return out
}

// uleb reads an unsigned LEB128 number of at most 64 bits
func (r *reader) uleb() uint64 {
	var v uint64
	for shift := 0; shift < 64; shift += 7 {
		c := r.byte()
		if r.err != nil {
			return 0
		}
		v |= uint64(c&0x7f) << shift
		if c&0x80 == 0 {
			return v
		}
	}
	r.err = errors.New("LEB128 number too long")
	return 0
}

// sleb reads a signed LEB128 number of at most 64 bits
func (r *reader) sleb() int64 {
	var v int64
	for shift := 0; shift < 64; shift += 7 {
		c := r.byte()
		if r.err != nil {
			return 0
		}
		v |= int64(c&0x7f) << shift
		if c&0x80 == 0 {
			if shift+7 < 64 && c&0x40 != 0 {
				v |= -1 << (shift + 7)
			}
			return v
		}
	}
	r.err = errors.New("LEB128 number too long")
	return 0
}

// count reads an unsigned LEB128 number as an int, at most math.MaxInt32
func (r *reader) count() int {
	n := 0
	for shift := 0; shift < 35; shift += 7 {
		c := r.byte()
		if r.err != nil {
			return 0
		}
		n |= int(c&0x7f) << shift
		if c&0x80 == 0 {
			if n > math.MaxInt32 {
				break
			}
			return n
		}
	}
	r.err = errors.New("number too large")
	return 0
}

// length reads the length of something that follows: at most the bytes that are left
func (r *reader) length() int {
	n := r.count()
	if r.err == nil && n > r.remaining() {
		r.err = errTruncated
		return 0
	}
	return n
}

// skipHashes skips a list of 32-byte hashes
func (r *reader) skipHashes() {
	n := r.count()
	if r.err == nil && n > r.remaining()/32 {
		r.err = errTruncated
		return
	}
	r.bytes(n * 32)
}

// columns reads the specifications and lengths of a list of columns
func (r *reader) columns() []column {
	n := r.count()
	if r.err != nil {
		return nil
	}
	if n > maxScanColumns {
		r.err = fmt.Errorf("more than %d columns: %w", maxScanColumns, errScanLimit)
		return nil
	}
	out := make([]column, 0, n)
	for range n {
		out = append(out, column{spec: r.uleb(), length: r.count()})
		if r.err != nil {
			return nil
		}
	}
	return out
}
