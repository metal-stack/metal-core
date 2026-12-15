package redis

import (
	"log/slog"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	"github.com/metal-stack/metal-core/cmd/internal/switcher/sonic/db"
	"github.com/metal-stack/metal-core/cmd/internal/switcher/sonic/db/test"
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
		},
		Instances: map[string]db.Instance{"redis": {Hostname: mr.Addr()}},
	}
	d, err := db.New(&cfg, db.SchemeRedis)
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
	return &testApplier{
		Applier: NewApplier(slog.Default(), d), server: mr,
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
