//go:build !unix

package filelock

import (
	"path/filepath"
	"sync"
)

var (
	localMu    sync.Mutex
	localLocks = make(map[string]*sync.Mutex)
)

// WithLock на не-Unix платформах (Windows) выполняет внутрипроцессную сериализацию по пути lockPath
// (файловый flock на Windows — no-op stub).
func WithLock(lockPath string, fn func() error) error {
	key := filepath.Clean(lockPath)
	localMu.Lock()
	m, ok := localLocks[key]
	if !ok {
		m = &sync.Mutex{}
		localLocks[key] = m
	}
	localMu.Unlock()

	m.Lock()
	defer m.Unlock()
	return fn()
}
