//go:build !linux

package scratch

// New returns a zeroed buffer of n bytes on the heap. Only Linux backs
// buffers with files.
func New(dir string, n int) (*Buffer, error) {
	return heap(n), nil
}
