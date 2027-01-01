package sonic

import (
	"context"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"

	"github.com/metal-stack/metal-core/cmd/internal/switcher/sonic/db"
	"github.com/metal-stack/metal-core/cmd/internal/switcher/types"
)

func TestGetPreviousCfg(t *testing.T) {
	mr := miniredis.RunT(t)
	databases := map[string]db.Database{"CONFIG_DB": {Id: 4, Instance: "redis", Separator: "|"}}
	for name, id := range map[string]int{"APPL_DB": 0, "ASIC_DB": 1, "COUNTERS_DB": 2} {
		databases[name] = db.Database{Id: id, Instance: "redis", Separator: ":"}
	}
	database, err := db.New(&db.Config{Databases: databases, Instances: map[string]db.Instance{"redis": {Hostname: mr.Addr()}}}, db.SchemeRedis)
	require.NoError(t, err)
	require.NoError(t, database.Config.CreateVrf(t.Context(), "Vrf20", 20))

	s := &Sonic{db: database}
	got, err := s.getPreviousCfg(t.Context())
	require.NoError(t, err)
	require.Equal(t, types.PreviousConfFromVrfs([]string{"Vrf20"}), got)

	s.previousCfg = &types.Conf{Name: "leaf01"}
	got, err = s.getPreviousCfg(t.Context())
	require.NoError(t, err)
	require.Same(t, s.previousCfg, got)

	s.previousCfg = nil
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = s.getPreviousCfg(ctx)
	require.Error(t, err)
}
