package gitindex

import "github.com/sourcegraph/zoekt/internal/scratch"

// contentSlab hands out the memory for file contents by sub-slicing shared
// buffers, which saves a heap allocation per file. With a directory, the
// buffers are scratch buffers there (see scratch.New), so the contents of
// the files waiting for their shard to be built count as page cache, which
// the kernel can write to disk, rather than as heap.
//
// Each returned slice has its capacity capped (3-index slice) so appending
// to one file's content cannot overwrite adjacent data. The slices must not
// be used after Close.
type contentSlab struct {
	dir  string
	cap  int
	buf  []byte
	bufs []*scratch.Buffer
}

func newContentSlab(dir string, slabCap int) *contentSlab {
	return &contentSlab{dir: dir, cap: slabCap}
}

// alloc returns a byte slice of length n. Files larger than a slab get a
// buffer of their own.
func (s *contentSlab) alloc(n int) ([]byte, error) {
	if n <= len(s.buf) {
		b := s.buf[:n:n]
		s.buf = s.buf[n:]
		return b, nil
	}
	buf, err := scratch.New(s.dir, max(n, s.cap))
	if err != nil {
		return nil, err
	}
	s.bufs = append(s.bufs, buf)
	if n >= s.cap {
		// Keep the rest of the current slab for smaller files.
		return buf.Bytes[:n:n], nil
	}
	s.buf = buf.Bytes[n:]
	return buf.Bytes[:n:n], nil
}

// Close releases the slabs.
func (s *contentSlab) Close() error {
	var firstErr error
	for _, b := range s.bufs {
		if err := b.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	s.buf, s.bufs = nil, nil
	return firstErr
}
