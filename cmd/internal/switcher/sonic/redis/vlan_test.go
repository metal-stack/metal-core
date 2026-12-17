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
		name             string
		bridgePortOidMap map[string]db.OID
	}{
		{name: "unknown oid"},
		{name: "stale oid", bridgePortOidMap: map[string]db.OID{"Ethernet0": "oid:0x1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newTestApplier(t, test.StringMap{"VLAN_MEMBER": test.StringMap{
				"Vlan4000|Ethernet0": test.StringMap{"tagging_mode": "untagged"},
				"Vlan4001|Ethernet0": test.StringMap{"tagging_mode": "tagged"},
				"Vlan4000|Ethernet4": test.StringMap{"tagging_mode": "untagged"},
			}})
			a.bridgePortOidMap = tt.bridgePortOidMap
			require.NoError(t, a.EnsureNotBridged(t.Context(), "Ethernet0"))
			a.refresh(t)
			require.Equal(t, test.HashMap{
				"VLAN_MEMBER|Vlan4000|Ethernet4": {"tagging_mode": "untagged"},
			}, a.config)
			require.NoError(t, a.EnsureNotBridged(t.Context(), "Ethernet0"))
		})
	}
}

func TestEnsureNotBridgedWaitsForKnownOid(t *testing.T) {
	a := newTestApplier(t, test.StringMap{"VLAN_MEMBER": test.StringMap{
		"Vlan4000|Ethernet0": test.StringMap{"tagging_mode": "untagged"},
	}})
	ctx := t.Context()
	const oid = db.OID("oid:0x3a00000000001")
	a.bridgePortOidMap = map[string]db.OID{"Ethernet0": oid}
	key := db.Key{"ASIC_STATE", "SAI_OBJECT_TYPE_BRIDGE_PORT", string(oid)}
	require.NoError(t, a.asicClient.HSet(ctx, key, db.Val{"SAI_BRIDGE_PORT_ATTR_TYPE": "SAI_BRIDGE_PORT_TYPE_PORT"}))
	done := make(chan error, 1)
	go func() { done <- a.EnsureNotBridged(ctx, "Ethernet0") }()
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
		name             string
		portOidMap       map[string]db.OID
		bridgePortOidMap map[string]db.OID
		seedPortNameMap  bool
	}{
		{
			name:       "unknown oid",
			portOidMap: map[string]db.OID{"Ethernet0": portOid},
		},
		{
			name:             "stale oid",
			portOidMap:       map[string]db.OID{"Ethernet0": portOid},
			bridgePortOidMap: map[string]db.OID{"Ethernet0": "oid:0x1"},
		},
		{
			name:            "unknown port and bridge port oid",
			seedPortNameMap: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newTestApplier(t, test.StringMap{"VLAN_MEMBER": test.StringMap{
				"Vlan4000|Ethernet0": test.StringMap{"tagging_mode": "untagged"},
			}})
			a.portOidMap = tt.portOidMap
			a.bridgePortOidMap = tt.bridgePortOidMap
			a.rifOidMap = map[string]db.OID{"Ethernet4": "oid:0x6000000000001"}
			ctx := t.Context()
			if tt.seedPortNameMap {
				require.NoError(t, a.countersClient.HSet(ctx, db.Key{"COUNTERS_PORT_NAME_MAP"}, db.Val{"Ethernet0": string(portOid)}))
			}
			key := db.Key{"ASIC_STATE", "SAI_OBJECT_TYPE_BRIDGE_PORT", string(bridgePortOid)}
			require.NoError(t, a.asicClient.HSet(ctx, key, db.Val{
				"SAI_BRIDGE_PORT_ATTR_TYPE":    "SAI_BRIDGE_PORT_TYPE_PORT",
				"SAI_BRIDGE_PORT_ATTR_PORT_ID": string(portOid),
			}))

			// Call cleanup directly: Apply's initial refresh must not mask the refresh being tested.
			done := make(chan error, 1)
			go func() { done <- a.EnsureNotBridged(ctx, "Ethernet0") }()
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
			require.Equal(t, bridgePortOid, a.bridgePortOidMap["Ethernet0"])
			require.Equal(t, map[string]db.OID{"Ethernet0": portOid}, a.portOidMap)
			require.Equal(t, map[string]db.OID{"Ethernet4": "oid:0x6000000000001"}, a.rifOidMap)
		})
	}
}

func TestEnsureNotBridgedWaitsForAsicOnlyBridgePort(t *testing.T) {
	a := newTestApplier(t, test.StringMap{})
	ctx := t.Context()
	const oid = db.OID("oid:0x3a00000000001")
	a.bridgePortOidMap = map[string]db.OID{"Ethernet0": oid}
	key := db.Key{"ASIC_STATE", "SAI_OBJECT_TYPE_BRIDGE_PORT", string(oid)}
	require.NoError(t, a.asicClient.HSet(ctx, key, db.Val{"SAI_BRIDGE_PORT_ATTR_TYPE": "SAI_BRIDGE_PORT_TYPE_PORT"}))

	done := make(chan error, 1)
	go func() { done <- a.EnsureNotBridged(ctx, "Ethernet0") }()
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
		err := a.EnsureNotBridged(t.Context(), "Ethernet0")
		a.server.SetError("")
		require.ErrorContains(t, err, "could not retrieve vlan membership")
		a.refresh(t)
		require.Contains(t, a.config, "VLAN_MEMBER|Vlan4000|Ethernet0")
	})

	t.Run("asic state read error", func(t *testing.T) {
		a := newTestApplier(t, test.StringMap{"VLAN_MEMBER": test.StringMap{
			"Vlan4000|Ethernet0": test.StringMap{"tagging_mode": "untagged"},
		}})
		a.bridgePortOidMap = map[string]db.OID{"Ethernet0": "oid:0x3a00000000001"}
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
		err := a.EnsureNotBridged(t.Context(), "Ethernet0")
		require.ErrorContains(t, err, "could not retrieve state data")
		a.refresh(t)
		require.Contains(t, a.config, "VLAN_MEMBER|Vlan4000|Ethernet0")
	})
}

func TestEnsureNotBridgedRespectsContextCancellation(t *testing.T) {
	a := newTestApplier(t, test.StringMap{"VLAN_MEMBER": test.StringMap{
		"Vlan4000|Ethernet0": test.StringMap{"tagging_mode": "untagged"},
	}})
	const oid = db.OID("oid:0x3a00000000001")
	a.bridgePortOidMap = map[string]db.OID{"Ethernet0": oid}
	key := db.Key{"ASIC_STATE", "SAI_OBJECT_TYPE_BRIDGE_PORT", string(oid)}
	require.NoError(t, a.asicClient.HSet(t.Context(), key, db.Val{"SAI_BRIDGE_PORT_ATTR_TYPE": "SAI_BRIDGE_PORT_TYPE_PORT"}))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.EnsureNotBridged(ctx, "Ethernet0") }()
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
