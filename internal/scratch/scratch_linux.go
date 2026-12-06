package scratch

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// New returns a zeroed buffer of n bytes. With a directory, the buffer is a
// deleted temporary file in dir mapped into memory, whose disk space New
// reserves up front so that writing to the buffer cannot fail. Without a
// directory, or if dir's file system cannot reserve space, the buffer is on
// the heap.
func New(dir string, n int) (*Buffer, error) {
	if dir == "" || n == 0 {
		return heap(n), nil
	}
	// The index directory may not exist before the first shard is written.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir, "zoekt-scratch-*")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	// The mapping keeps the file until it is unmapped.
	if err := os.Remove(f.Name()); err != nil {
		return nil, err
	}
	// Writing to a page of a sparse file that the file system cannot
	// allocate raises SIGBUS, so reserve every page first.
	if err := unix.Fallocate(int(f.Fd()), 0, 0, int64(n)); err != nil {
		if errors.Is(err, unix.EOPNOTSUPP) {
			return heap(n), nil
		}
		return nil, &os.PathError{Op: "fallocate", Path: f.Name(), Err: err}
	}
	data, err := unix.Mmap(int(f.Fd()), 0, n, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return nil, &os.PathError{Op: "mmap", Path: f.Name(), Err: err}
	}
	return &Buffer{Bytes: data, release: func() error { return unix.Munmap(data) }}, nil
}
