package redis

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2/server"
	"github.com/metal-stack/metal-core/cmd/internal/switcher/sonic/db"
	"github.com/metal-stack/metal-core/cmd/internal/switcher/sonic/db/test"
	"github.com/stretchr/testify/require"
)

func TestEnsureNotBridgedConfigurationOnly(t *testing.T) {
	tests := []struct {
		name  string
		stale bool
	}{
		{name: "unknown oid"},
		{name: "stale oid", stale: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newTestApplier(t, test.StringMap{"VLAN_MEMBER": test.StringMap{
				"Vlan4000|Ethernet0": test.StringMap{"tagging_mode": "untagged"},
				"Vlan4001|Ethernet0": test.StringMap{"tagging_mode": "tagged"},
				"Vlan4000|Ethernet4": test.StringMap{"tagging_mode": "untagged"},
			}})
			if tt.stale {
				key := a.seedBridgePort(t, "Ethernet0", "oid:0x1000000000001", "oid:0x1")
				require.NoError(t, a.asicClient.Del(t.Context(), key))
			}
			require.NoError(t, a.ensureNotBridged(t.Context(), "Ethernet0"))
			a.refresh(t)
			require.Equal(t, test.HashMap{
				"VLAN_MEMBER|Vlan4000|Ethernet4": {"tagging_mode": "untagged"},
			}, a.config)
			require.NoError(t, a.ensureNotBridged(t.Context(), "Ethernet0"))
		})
	}
}

func TestEnsureNotBridgedWaitsForKnownOid(t *testing.T) {
	a := newTestApplier(t, test.StringMap{"VLAN_MEMBER": test.StringMap{
		"Vlan4000|Ethernet0": test.StringMap{"tagging_mode": "untagged"},
	}})
	ctx := t.Context()
	key := a.seedBridgePort(t, "Ethernet0", "oid:0x1000000000001", "oid:0x3a00000000001")
	done := make(chan error, 1)
	go func() { done <- a.ensureNotBridged(ctx, "Ethernet0") }()
	require.Eventually(t, func() bool {
		return !a.server.DB(4).Exists("VLAN_MEMBER|Vlan4000|Ethernet0")
	}, time.Second, time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("cleanup returned before the known ASIC entry was removed: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	require.NoError(t, a.asicClient.Del(ctx, key))
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("cleanup did not finish after removing the fixture ASIC entry")
	}
}

func TestEnsureNotBridgedRefreshesOidAndWaits(t *testing.T) {
	const (
		portOid       = db.OID("oid:0x1000000000001")
		bridgePortOid = db.OID("oid:0x3a00000000001")
	)
	tests := []struct {
		name  string
		setup func(t *testing.T, a *testApplier)
	}{
		{
			name: "unknown oid",
			setup: func(t *testing.T, a *testApplier) {
				require.NoError(t, a.countersClient.HSet(t.Context(), db.Key{"COUNTERS_PORT_NAME_MAP"}, db.Val{"Ethernet0": string(portOid)}))
				require.NoError(t, a.portState.Refresh(t.Context()))
			},
		},
		{
			name: "stale oid",
			setup: func(t *testing.T, a *testApplier) {
				key := a.seedBridgePort(t, "Ethernet0", portOid, "oid:0x1")
				require.NoError(t, a.asicClient.Del(t.Context(), key))
			},
		},
		{
			name:  "unknown port and bridge port oid",
			setup: func(*testing.T, *testApplier) {},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newTestApplier(t, test.StringMap{"VLAN_MEMBER": test.StringMap{
				"Vlan4000|Ethernet0": test.StringMap{"tagging_mode": "untagged"},
			}})
			ctx := t.Context()
			tt.setup(t, a)
			key := a.addBridgePort(t, "Ethernet0", portOid, bridgePortOid)

			// Call cleanup directly: Apply's initial refresh must not mask the refresh being tested.
			done := make(chan error, 1)
			go func() { done <- a.ensureNotBridged(ctx, "Ethernet0") }()
			require.Eventually(t, func() bool {
				return !a.server.DB(4).Exists("VLAN_MEMBER|Vlan4000|Ethernet0")
			}, time.Second, time.Millisecond)
			select {
			case err := <-done:
				t.Fatalf("cleanup returned before the refreshed ASIC entry was removed: %v", err)
			case <-time.After(150 * time.Millisecond):
			}
			require.NoError(t, a.asicClient.Del(ctx, key))
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(2 * time.Second):
				t.Fatal("cleanup did not finish after removing the fixture ASIC entry")
			}
		})
	}
}

func TestEnsureNotBridgedWaitsForAsicOnlyBridgePort(t *testing.T) {
	a := newTestApplier(t, test.StringMap{})
	ctx := t.Context()
	key := a.seedBridgePort(t, "Ethernet0", "oid:0x1000000000001", "oid:0x3a00000000001")

	done := make(chan error, 1)
	go func() { done <- a.ensureNotBridged(ctx, "Ethernet0") }()
	select {
	case err := <-done:
		t.Fatalf("cleanup returned before the ASIC-only entry was removed: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	require.NoError(t, a.asicClient.Del(ctx, key))
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("cleanup did not finish after removing the ASIC-only entry")
	}
}

func TestEnsureNotBridgedReadErrorPreservesConfiguration(t *testing.T) {
	t.Run("vlan membership read error", func(t *testing.T) {
		a := newTestApplier(t, test.StringMap{"VLAN_MEMBER": test.StringMap{
			"Vlan4000|Ethernet0": test.StringMap{"tagging_mode": "untagged"},
		}})
		a.server.SetError("ERR injected read failure")
		err := a.ensureNotBridged(t.Context(), "Ethernet0")
		a.server.SetError("")
		require.ErrorContains(t, err, "could not retrieve vlan membership")
		a.refresh(t)
		require.Contains(t, a.config, "VLAN_MEMBER|Vlan4000|Ethernet0")
	})

	t.Run("asic state read error", func(t *testing.T) {
		a := newTestApplier(t, test.StringMap{"VLAN_MEMBER": test.StringMap{
			"Vlan4000|Ethernet0": test.StringMap{"tagging_mode": "untagged"},
		}})
		a.seedBridgePort(t, "Ethernet0", "oid:0x1000000000001", "oid:0x3a00000000001")
		a.server.Server().SetPreHook(func(peer *server.Peer, cmd string, _ ...string) bool {
			if cmd == "CLUSTER" {
				peer.WriteError("ERR This instance has cluster support disabled")
				return true
			}
			if cmd == "EXISTS" {
				peer.WriteError("ERR injected asic read failure")
				return true
			}
			return false
		})
		err := a.ensureNotBridged(t.Context(), "Ethernet0")
		require.ErrorContains(t, err, "could not retrieve state data")
		a.refresh(t)
		require.Contains(t, a.config, "VLAN_MEMBER|Vlan4000|Ethernet0")
	})
}

func TestEnsureNotBridgedRespectsContextCancellation(t *testing.T) {
	a := newTestApplier(t, test.StringMap{"VLAN_MEMBER": test.StringMap{
		"Vlan4000|Ethernet0": test.StringMap{"tagging_mode": "untagged"},
	}})
	a.seedBridgePort(t, "Ethernet0", "oid:0x1000000000001", "oid:0x3a00000000001")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.ensureNotBridged(ctx, "Ethernet0") }()
	require.Eventually(t, func() bool {
		return !a.server.DB(4).Exists("VLAN_MEMBER|Vlan4000|Ethernet0")
	}, time.Second, time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("cleanup returned before context cancellation: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorContains(t, err, "still bridged")
	case <-time.After(time.Second):
		t.Fatal("cleanup did not return promptly after context cancellation")
	}
}
