package index

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

var metaPathLocks sync.Map // map[string]*sync.Mutex

func metaMutexFor(lockPath string) *sync.Mutex {
	v, ok := metaPathLocks.Load(lockPath)
	if ok {
		return v.(*sync.Mutex)
	}
	mu := &sync.Mutex{}
	actual, _ := metaPathLocks.LoadOrStore(lockPath, mu)
	return actual.(*sync.Mutex)
}

// WithMetaLock serializes read-modify-rename updates to shard .meta files in
// the same index directory across goroutines and processes.
func WithMetaLock(shardPath string, fn func() error) error {
	dir := filepath.Dir(shardPath)
	if absDir, err := filepath.Abs(dir); err == nil {
		dir = absDir
	}
	lockPath := filepath.Join(dir, ".meta.lock")

	mu := metaMutexFor(lockPath)
	mu.Lock()
	defer mu.Unlock()

	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o666&^umask)
	if err != nil {
		return fmt.Errorf("opening meta lock %s: %w", lockPath, err)
	}
	defer f.Close()

	if err := lockMetaFile(f); err != nil {
		return fmt.Errorf("locking meta lock %s: %w", lockPath, err)
	}
	defer func() {
		_ = unlockMetaFile(f)
	}()

	return fn()
}
