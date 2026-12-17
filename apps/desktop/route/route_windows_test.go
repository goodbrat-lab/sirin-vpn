//go:build windows

package route

import (
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestRouteStatePersistenceRoundTrip(t *testing.T) {
	origPath := routeStatePath
	t.Cleanup(func() { routeStatePath = origPath })

	routeStatePath = filepath.Join(t.TempDir(), "Sirin", "routes_state.json")

	routes := []RouteEntry{
		{
			IfIndex:   12,
			Dst:       net.IPv4(77, 88, 8, 8),
			PrefixLen: 32,
			NextHop:   net.IPv4(192, 168, 1, 1),
			Metric:    5,
		},
		{
			IfIndex:   12,
			Dst:       net.IPv4(93, 158, 134, 0),
			PrefixLen: 24,
			NextHop:   net.IPv4(192, 168, 1, 1),
			Metric:    5,
		},
	}

	if err := saveRouteState(42, routes); err != nil {
		t.Fatalf("saveRouteState failed: %v", err)
	}

	st, err := loadRouteState()
	if err != nil {
		t.Fatalf("loadRouteState failed: %v", err)
	}
	if st.IfIndex != 42 {
		t.Fatalf("expected IfIndex=42, got %d", st.IfIndex)
	}
	if len(st.Routes) != 2 {
		t.Fatalf("expected 2 persisted routes, got %d", len(st.Routes))
	}
	if st.Routes[0].Dst != "77.88.8.8" || st.Routes[0].PrefixLen != 32 || st.Routes[0].NextHop != "192.168.1.1" {
		t.Fatalf("unexpected persisted route[0]: %+v", st.Routes[0])
	}

	removeRouteState()
	if _, err := os.Stat(routeStatePath); !os.IsNotExist(err) {
		t.Fatalf("expected routeStatePath to be removed, stat err=%v", err)
	}
}
