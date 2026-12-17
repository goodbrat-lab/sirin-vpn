package filelock

import (
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

func TestWithLockSerializesAccess(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "clients.json.lock")
	var active atomic.Int32
	var maxConcurrent atomic.Int32
	var counter int

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := WithLock(lockPath, func() error {
				cur := active.Add(1)
				for {
					prev := maxConcurrent.Load()
					if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
						break
					}
				}
				counter++
				active.Add(-1)
				return nil
			})
			if err != nil {
				t.Errorf("WithLock: %v", err)
			}
		}()
	}
	wg.Wait()

	if maxConcurrent.Load() != 1 {
		t.Fatalf("expected mutual exclusion (max=1), got %d", maxConcurrent.Load())
	}
	if counter != 20 {
		t.Fatalf("expected counter=20, got %d", counter)
	}
}
