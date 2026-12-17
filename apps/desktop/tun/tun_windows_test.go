//go:build windows

package tun

import (
	"testing"
)

func TestClosedInterfaceReadWriteSafe(t *testing.T) {
	iface := &Interface{
		name:    "Sirin-Test",
		mtu:     1280,
		closeCh: make(chan struct{}),
	}
	iface.closed.Store(true)
	close(iface.closeCh)

	if got := iface.ReadBatch(); got != nil {
		t.Fatalf("expected nil from ReadBatch on closed interface, got %v", got)
	}
	if ok := iface.WriteBatch([]byte{0, 4, 1, 2, 3, 4}); ok {
		t.Fatal("expected false from WriteBatch on closed interface")
	}
}
