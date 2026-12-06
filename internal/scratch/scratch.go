// Package scratch provides large buffers that the kernel can page out to
// disk, for data an index build writes once and reads back later.
package scratch

// Buffer is a byte slice of a fixed size. Unlike a slice on the heap, its
// pages can belong to a file, so they count as page cache that the kernel
// writes back and reclaims under memory pressure, rather than as memory the
// process holds.
type Buffer struct {
	// Bytes is the buffer. It must not be used after Close.
	Bytes   []byte
	release func() error
}

// Close releases the buffer.
func (b *Buffer) Close() error {
	if b.release == nil {
		return nil
	}
	err := b.release()
	b.Bytes, b.release = nil, nil
	return err
}

func heap(n int) *Buffer {
	return &Buffer{Bytes: make([]byte, n)}
}
