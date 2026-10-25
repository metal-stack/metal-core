package redis

import (
	"log/slog"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	"github.com/metal-stack/metal-core/cmd/internal/switcher/sonic/db"
	"github.com/metal-stack/metal-core/cmd/internal/switcher/sonic/db/test"
	"github.com/metal-stack/metal-core/cmd/internal/switcher/sonic/quirks"
	"github.com/stretchr/testify/require"
	"github.com/valkey-io/valkey-go"
)

const (
	sep      = "|"
	colonSep = ":"
)

type testApplier struct {
	*Applier
	server         *miniredis.Miniredis
	asicClient     *db.Client
	configClient   valkey.Client
	countersClient *db.Client
	config         test.HashMap
}

func newTestApplier(t *testing.T, data test.StringMap) *testApplier {
	t.Helper()
	mr := miniredis.RunT(t)
	// SONiC uses standalone Redis; interface teardown can span hash slots.
	mr.Server().SetPreHook(func(peer *server.Peer, cmd string, _ ...string) bool {
		if cmd == "CLUSTER" {
			peer.WriteError("ERR This instance has cluster support disabled")
			return true
		}
		return false
	})
	cfg := db.Config{
		Databases: map[string]db.Database{
			"APPL_DB":     {Id: 0, Instance: "redis", Separator: colonSep},
			"ASIC_DB":     {Id: 1, Instance: "redis", Separator: colonSep},
			"CONFIG_DB":   {Id: 4, Instance: "redis", Separator: sep},
			"COUNTERS_DB": {Id: 2, Instance: "redis", Separator: colonSep},
			"STATE_DB":    {Id: 6, Instance: "redis", Separator: sep},
		},
		Instances: map[string]db.Instance{"redis": {Hostname: mr.Addr()}},
	}
	d, err := db.New(&cfg, slog.Default(), db.SchemeRedis)
	require.NoError(t, err)
	newClient := func(name string) valkey.Client {
		t.Helper()
		client, err := valkey.NewClient(valkey.ClientOption{
			InitAddress: []string{mr.Addr()}, SelectDB: cfg.Databases[name].Id, DisableCache: true,
		})
		require.NoError(t, err)
		t.Cleanup(client.Close)
		return client
	}
	asic, config, counters := newClient("ASIC_DB"), newClient("CONFIG_DB"), newClient("COUNTERS_DB")
	require.NoError(t, test.LoadData(t.Context(), config, data, sep))
	applier, err := NewApplier(slog.Default(), d, quirks.QuirkProfiles["community_old"]())
	require.NoError(t, err)
	return &testApplier{
		Applier: applier, server: mr,
		asicClient: db.NewClient(asic, colonSep), configClient: config,
		countersClient: db.NewClient(counters, colonSep),
	}
}

func (a *testApplier) refresh(t *testing.T) {
	t.Helper()
	data, err := test.GetData(t.Context(), a.configClient, sep)
	require.NoError(t, err)
	a.config = data
}

func (a *testApplier) keysWithPrefix(prefix string) []string {
	var keys []string
	for k := range a.config {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	return keys
}

// seedRif makes the given router interface OID known to the port state.
func (a *testApplier) seedRif(t *testing.T, interfaceName string, oid db.OID) {
	t.Helper()
	require.NoError(t, a.countersClient.HSet(t.Context(), db.Key{"COUNTERS_RIF_NAME_MAP"}, db.Val{interfaceName: string(oid)}))
	require.NoError(t, a.portState.Refresh(t.Context()))
}

// addBridgePort creates a bridge port in the ASIC_DB without refreshing the port state.
func (a *testApplier) addBridgePort(t *testing.T, interfaceName string, portOid, bridgePortOid db.OID) db.Key {
	t.Helper()
	require.NoError(t, a.countersClient.HSet(t.Context(), db.Key{"COUNTERS_PORT_NAME_MAP"}, db.Val{interfaceName: string(portOid)}))
	key := db.Key{"ASIC_STATE", "SAI_OBJECT_TYPE_BRIDGE_PORT", string(bridgePortOid)}
	require.NoError(t, a.asicClient.HSet(t.Context(), key, db.Val{
		"SAI_BRIDGE_PORT_ATTR_TYPE":    "SAI_BRIDGE_PORT_TYPE_PORT",
		"SAI_BRIDGE_PORT_ATTR_PORT_ID": string(portOid),
	}))
	return key
}

// seedBridgePort creates a bridge port in the ASIC_DB and makes it known to the port state.
func (a *testApplier) seedBridgePort(t *testing.T, interfaceName string, portOid, bridgePortOid db.OID) db.Key {
	t.Helper()
	key := a.addBridgePort(t, interfaceName, portOid, bridgePortOid)
	require.NoError(t, a.portState.Refresh(t.Context()))
	return key
}
