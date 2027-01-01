package core

import (
	_ "embed"
	"fmt"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"
	"github.com/valkey-io/valkey-go"

	apiv2 "github.com/metal-stack/api/go/metalstack/api/v2"
	"github.com/metal-stack/metal-core/cmd/internal/switcher/cumulus"
	"github.com/metal-stack/metal-core/cmd/internal/switcher/sonic/db"
	"github.com/metal-stack/metal-core/cmd/internal/switcher/sonic/db/test"
	"github.com/metal-stack/metal-core/cmd/internal/switcher/sonic/redis"
	"github.com/metal-stack/metal-core/cmd/internal/switcher/templates"
	"github.com/metal-stack/metal-core/cmd/internal/switcher/types"
)

var (
	// leafPeering has machines of the private networks 30 and 31. The storage network 20 and the internet 104009 have no machines here.
	leafPeering = &apiv2.Switch{
		Id: "sonic-leaf03",
		Nics: []*apiv2.SwitchNic{
			{Name: "Ethernet0", Vrf: new("vrf30"), BgpFilter: &apiv2.BGPFilter{Cidrs: []string{"10.30.0.0/24", "2001:db8:30::/64", "212.1.1.4/32"}}},
			{Name: "Ethernet1", Vrf: new("vrf31"), BgpFilter: &apiv2.BGPFilter{Cidrs: []string{"10.31.0.0/24"}}},
		},
		VrfPeerings: []*apiv2.SwitchVRFPeering{
			{Vrf: "vrf30", Prefixes: []string{"212.1.1.4/32", "2001:db8:30::/64"}, PeerVrf: "vrf104009", PeerPrefixes: []string{"212.1.1.0/24", "0.0.0.0/0", "::/0"}},
			{Vrf: "vrf30", Prefixes: []string{"10.30.0.0/24", "2001:db8:30::/64"}, PeerVrf: "vrf20", PeerPrefixes: []string{"10.20.0.0/24", "2001:db8:20::/64"}},
			{Vrf: "vrf31", Prefixes: []string{"10.31.0.0/24"}, PeerVrf: "vrf20", PeerPrefixes: []string{"10.20.0.0/24"}},
			// no machines of this private network at the switch
			{Vrf: "vrf32", Prefixes: []string{"10.32.0.0/24"}, PeerVrf: "vrf21", PeerPrefixes: []string{"10.21.0.0/24"}},
		},
	}

	//go:embed testdata/leaf03-peering-frr.conf
	wantSonicPeeringFRRConf string
)

func TestSonicPeering(t *testing.T) {
	core := New(testcoreCfgSonic)

	cfg, err := core.buildSwitcherConfig(leafPeering)
	require.NoError(t, err)

	if diff := cmp.Diff(wantSonicPeeringFRRConf, renderTemplate(t, templates.SonicFrrTemplate(""), cfg)); diff != "" {
		t.Errorf("frr.conf diff = %s", diff)
	}

	// SONiC has to know the VRFs of the peered networks as well
	mr := miniredis.RunT(t)
	databases := map[string]db.Database{}
	for name, id := range map[string]int{"APPL_DB": 0, "ASIC_DB": 1, "COUNTERS_DB": 2} {
		databases[name] = db.Database{Id: id, Instance: "redis", Separator: ":"}
	}
	databases["CONFIG_DB"] = db.Database{Id: 4, Instance: "redis", Separator: "|"}
	database, err := db.New(&db.Config{Databases: databases, Instances: map[string]db.Instance{"redis": {Hostname: mr.Addr()}}}, db.SchemeRedis)
	require.NoError(t, err)
	vc, err := valkey.NewClient(valkey.ClientOption{InitAddress: []string{mr.Addr()}, DisableCache: true, SelectDB: 4})
	require.NoError(t, err)
	require.NoError(t, test.LoadData(t.Context(), vc, test.StringMap{
		"PORT": test.StringMap{
			"Ethernet0":   test.StringMap{"admin_status": "up"},
			"Ethernet1":   test.StringMap{"admin_status": "up"},
			"Ethernet120": test.StringMap{"admin_status": "up"},
			"Ethernet124": test.StringMap{"admin_status": "up"},
		},
		"VXLAN_TUNNEL": test.StringMap{"vtep": test.StringMap{"src_ip": testcoreLoopback}},
	}, "|"))

	applier := redis.NewTestApplier(testcoreLog, database)
	require.NoError(t, applier.Apply(t.Context(), cfg))
	require.ElementsMatch(t, []string{"VRF|Vrf20", "VRF|Vrf30", "VRF|Vrf31", "VRF|Vrf104009"}, vrfKeys(t, vc))
	requireVxlanMappings(t, vc, cfg)

	previousCfg := cfg
	existingVrfs, err := database.Config.GetVrfs(t.Context())
	require.NoError(t, err)

	// without the peerings, the VRFs without machines are removed again
	withoutPeerings := &apiv2.Switch{Id: leafPeering.Id, Nics: leafPeering.Nics}
	previousVrfs := cfg.Ports.Vrfs
	cfg, err = core.buildSwitcherConfig(withoutPeerings)
	require.NoError(t, err)
	for name, vrf := range cfg.Ports.Vrfs {
		// on a switch, the VLANs of existing VRFs are read from the kernel
		vrf.VLANID = previousVrfs[name].VLANID
	}
	require.NotContains(t, renderTemplate(t, templates.SonicFrrTemplate(""), cfg), "PEERING")

	// the peerings are ended the same way if the previous config is unknown after a restart of metal-core
	require.Equal(t,
		renderTemplate(t, templates.SonicFrrTemplate(""), cfg.EndRemovedPeerings(previousCfg)),
		renderTemplate(t, templates.SonicFrrTemplate(""), cfg.EndRemovedPeerings(types.PreviousConfFromVrfs(existingVrfs))),
	)

	require.NoError(t, applier.Apply(t.Context(), cfg))
	require.ElementsMatch(t, []string{"VRF|Vrf30", "VRF|Vrf31"}, vrfKeys(t, vc))
	requireVxlanMappings(t, vc, cfg)
}

// requireVxlanMappings checks that there is a VLAN, a VLAN interface and a VXLAN mapping for every VRF of the config, and no others.
func requireVxlanMappings(t *testing.T, vc valkey.Client, cfg *types.Conf) {
	t.Helper()

	want := map[string]map[string]string{}
	for name, vrf := range cfg.Ports.Vrfs {
		vlan := fmt.Sprintf("Vlan%d", vrf.VLANID)
		want["VLAN|"+vlan] = map[string]string{"vlanid": fmt.Sprint(vrf.VLANID)}
		want["VLAN_INTERFACE|"+vlan] = map[string]string{"vrf_name": name}
		want["SUPPRESS_VLAN_NEIGH|"+vlan] = map[string]string{"suppress": "on"}
		want[fmt.Sprintf("VXLAN_TUNNEL_MAP|vtep|map_%d_%s", vrf.VNI, vlan)] = map[string]string{"vlan": vlan, "vni": fmt.Sprint(vrf.VNI)}
	}

	actual := map[string]map[string]string{}
	for _, pattern := range []string{"VLAN|*", "VLAN_INTERFACE|*", "SUPPRESS_VLAN_NEIGH|*", "VXLAN_TUNNEL_MAP|*"} {
		keys, err := vc.Do(t.Context(), vc.B().Keys().Pattern(pattern).Build()).AsStrSlice()
		require.NoError(t, err)
		for _, key := range keys {
			actual[key], err = vc.Do(t.Context(), vc.B().Hgetall().Key(key).Build()).AsStrMap()
			require.NoError(t, err)
		}
	}
	require.Equal(t, want, actual)
}

func vrfKeys(t *testing.T, vc valkey.Client) []string {
	t.Helper()
	keys, err := vc.Do(t.Context(), vc.B().Keys().Pattern("VRF|*").Build()).AsStrSlice()
	require.NoError(t, err)
	return keys
}

func TestCumulusIgnoresPeerings(t *testing.T) {
	cfg := testcoreCfgCumulus
	cfg.NOS = cumulus.New(testcoreLog, "", "")

	actual, err := New(cfg).buildSwitcherConfig(leafPeering)
	require.NoError(t, err)
	require.Empty(t, actual.Peerings)
	require.Len(t, actual.Ports.Vrfs, 2)
}
