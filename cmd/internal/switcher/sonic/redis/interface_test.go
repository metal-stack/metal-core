package redis

import (
	"testing"
	"time"

	"github.com/metal-stack/metal-core/cmd/internal/switcher/sonic/db"
	"github.com/metal-stack/metal-core/cmd/internal/switcher/sonic/db/test"
	"github.com/stretchr/testify/require"
)

func TestEnsureNotRoutedConfigurationOnly(t *testing.T) {
	tests := []struct {
		name     string
		staleOid db.OID
	}{
		{name: "unknown oid"},
		{name: "stale oid", staleOid: "oid:0x1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newTestApplier(t, test.StringMap{"INTERFACE": test.StringMap{
				"Ethernet0": test.StringMap{"vrf_name": "Vrf100"},
				"Ethernet4": test.StringMap{"vrf_name": "Vrf200"},
			}})
			if tt.staleOid != "" {
				a.seedRif(t, "Ethernet0", tt.staleOid)
			}
			require.NoError(t, a.ensureNotRouted(t.Context(), "Ethernet0"))
			a.refresh(t)
			require.Empty(t, a.keysWithPrefix("INTERFACE|Ethernet0"))
			require.Equal(t, map[string]string{"vrf_name": "Vrf200"}, a.config["INTERFACE|Ethernet4"])
			require.NoError(t, a.ensureNotRouted(t.Context(), "Ethernet0"))
		})
	}
}

func TestEnsureNotRoutedRefreshesOidAndWaits(t *testing.T) {
	tests := []struct {
		name     string
		staleOid db.OID
	}{
		{name: "unknown oid"},
		{name: "stale oid", staleOid: "oid:0x1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newTestApplier(t, test.StringMap{"INTERFACE": test.StringMap{
				"Ethernet0": test.StringMap{"vrf_name": "Vrf100"},
			}})
			if tt.staleOid != "" {
				a.seedRif(t, "Ethernet0", tt.staleOid)
			}
			ctx := t.Context()
			const oid = db.OID("oid:0x6000000000001")
			key := db.Key{"ASIC_STATE", "SAI_OBJECT_TYPE_ROUTER_INTERFACE", string(oid)}
			require.NoError(t, a.countersClient.HSet(ctx, db.Key{"COUNTERS_RIF_NAME_MAP"}, db.Val{"Ethernet0": string(oid)}))
			require.NoError(t, a.asicClient.HSet(ctx, key, db.Val{"SAI_ROUTER_INTERFACE_ATTR_TYPE": "SAI_ROUTER_INTERFACE_TYPE_PORT"}))

			// Call cleanup directly: Apply's initial refresh must not mask the refresh being tested.
			done := make(chan error, 1)
			go func() { done <- a.ensureNotRouted(ctx, "Ethernet0") }()
			require.Eventually(t, func() bool {
				return !a.server.DB(4).Exists("INTERFACE|Ethernet0")
			}, time.Second, time.Millisecond)
			select {
			case err := <-done:
				t.Fatalf("cleanup returned before the known ASIC entry was removed: %v", err)
			default:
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

func TestEnsureNotRoutedReadErrorPreservesConfiguration(t *testing.T) {
	a := newTestApplier(t, test.StringMap{"INTERFACE": test.StringMap{
		"Ethernet0": test.StringMap{"vrf_name": "Vrf100"},
	}})
	a.server.SetError("ERR injected read failure")
	err := a.ensureNotRouted(t.Context(), "Ethernet0")
	a.server.SetError("")
	require.ErrorContains(t, err, "could not retrieve interface configuration")
	a.refresh(t)
	require.Equal(t, "Vrf100", a.config["INTERFACE|Ethernet0"]["vrf_name"])
}
