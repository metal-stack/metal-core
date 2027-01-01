package types

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"
)

func TestFillPeerings(t *testing.T) {
	const (
		private = "Vrf30"
		storage = "Vrf20"
	)
	storagePeering := Peering{Vrf: private, Prefixes: []string{"10.30.0.0/24"}, PeerVrf: storage, PeerPrefixes: []string{"10.20.0.0/24"}}

	privateExchange := &RouteExchange{
		Filter: Filter{
			IPPrefixLists: []IPPrefixList{{AddressFamily: "ip", Name: "Vrf30-import-10-prefixes", Spec: "permit 10.20.0.0/24 le 32"}},
			RouteMaps: []RouteMap{{Name: "Vrf30-import", Policy: "permit", Order: 10, Entries: []string{
				"match source-vrf Vrf20",
				"match ip address prefix-list Vrf30-import-10-prefixes",
				"set local-preference 200",
				"set comm-list PEERING-LOCAL delete",
			}}},
		},
		Import4:        []string{storage},
		ExportRouteMap: "PEERING-EXPORT-PRIVATE",
	}
	storageExchange := &RouteExchange{
		Filter: Filter{
			IPPrefixLists: []IPPrefixList{{AddressFamily: "ip", Name: "Vrf20-import-10-prefixes", Spec: "permit 10.30.0.0/24 le 32"}},
			RouteMaps: []RouteMap{{Name: "Vrf20-import", Policy: "permit", Order: 10, Entries: []string{
				"match source-vrf Vrf30",
				"match ip address prefix-list Vrf20-import-10-prefixes",
				"match community PEERING-LOCAL",
			}}},
		},
		Import4:        []string{private},
		ExportRouteMap: "PEERING-EXPORT-PEER",
	}

	tests := []struct {
		name     string
		vrfs     Vrfs
		peerings []Peering
		want     map[string]*RouteExchange
		wantErr  bool
	}{
		{
			name: "no peering",
			vrfs: Vrfs{private: {VNI: 30, Neighbors: []string{"Ethernet0"}, Cidrs: []string{"10.30.0.0/24"}}},
			want: map[string]*RouteExchange{private: nil},
		},
		{
			name:     "peered network without machines at this switch is created",
			vrfs:     Vrfs{private: {VNI: 30, Neighbors: []string{"Ethernet0"}, Cidrs: []string{"10.30.0.0/24"}}},
			peerings: []Peering{storagePeering},
			want:     map[string]*RouteExchange{private: privateExchange, storage: storageExchange},
		},
		{
			name: "peered network with machines at this switch",
			vrfs: Vrfs{
				private: {VNI: 30, Neighbors: []string{"Ethernet0"}, Cidrs: []string{"10.30.0.0/24"}},
				storage: {VNI: 20, Neighbors: []string{"Ethernet1"}, Cidrs: []string{"10.20.0.0/24"}},
			},
			peerings: []Peering{storagePeering},
			want:     map[string]*RouteExchange{private: privateExchange, storage: storageExchange},
		},
		{
			name: "duplicate peering does not change anything",
			vrfs: Vrfs{private: {VNI: 30, Neighbors: []string{"Ethernet0"}, Cidrs: []string{"10.30.0.0/24"}}},
			peerings: []Peering{
				storagePeering, storagePeering,
			},
			want: map[string]*RouteExchange{private: privateExchange, storage: storageExchange},
		},
		{
			name:     "no machines of the private network at this switch",
			vrfs:     Vrfs{storage: {VNI: 20, Neighbors: []string{"Ethernet1"}, Cidrs: []string{"10.20.0.0/24"}}},
			peerings: []Peering{storagePeering},
			want:     map[string]*RouteExchange{storage: nil},
		},
		{
			name:     "invalid prefix",
			vrfs:     Vrfs{private: {VNI: 30, Neighbors: []string{"Ethernet0"}, Cidrs: []string{"10.30.0.0/24"}}},
			peerings: []Peering{{Vrf: private, Prefixes: []string{"foo"}, PeerVrf: storage, PeerPrefixes: []string{"10.20.0.0/24"}}},
			wantErr:  true,
		},
		{
			name:     "invalid vrf name",
			vrfs:     Vrfs{private: {VNI: 30, Neighbors: []string{"Ethernet0"}, Cidrs: []string{"10.30.0.0/24"}}},
			peerings: []Peering{{Vrf: private, Prefixes: []string{"10.30.0.0/24"}, PeerVrf: "storage", PeerPrefixes: []string{"10.20.0.0/24"}}},
			wantErr:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Conf{Ports: Ports{Vrfs: tt.vrfs}, Peerings: tt.peerings}
			require.NoError(t, c.FillRouteMapsAndIPPrefixLists())

			err := c.FillPeerings()
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			got := map[string]*RouteExchange{}
			for name, vrf := range c.Ports.Vrfs {
				got[name] = vrf.RouteExchange
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("FillPeerings() diff = %s", diff)
			}
		})
	}
}

func TestFillPeerings_Mutual(t *testing.T) {
	c := &Conf{
		Ports: Ports{Vrfs: Vrfs{
			"Vrf30": {VNI: 30, Neighbors: []string{"Ethernet0"}, Cidrs: []string{"10.30.0.0/24"}},
			"Vrf31": {VNI: 31, Neighbors: []string{"Ethernet1"}, Cidrs: []string{"10.31.0.0/24"}},
		}},
		Peerings: []Peering{
			{Vrf: "Vrf30", Prefixes: []string{"10.30.0.0/24"}, PeerVrf: "Vrf31", PeerPrefixes: []string{"10.31.0.0/24"}},
			{Vrf: "Vrf31", Prefixes: []string{"10.31.0.0/24"}, PeerVrf: "Vrf30", PeerPrefixes: []string{"10.30.0.0/24"}},
		},
	}
	require.NoError(t, c.FillRouteMapsAndIPPrefixLists())
	require.NoError(t, c.FillPeerings())

	for name, vrf := range c.Ports.Vrfs {
		require.Equal(t, "PEERING-EXPORT-PRIVATE", vrf.RouteExchange.ExportRouteMap, name)
		require.Contains(t, vrf.RouteMaps[0].Entries, "set community 64999:2 additive", name)

		maps := vrf.RouteExchange.RouteMaps
		require.Len(t, maps, 2, name)
		// machines at this switch are announced to the other leaves of this network, so they have to keep the community
		require.Contains(t, maps[0].Entries, "match community PEERING-LOCAL", name)
		require.NotContains(t, maps[0].Entries, "set comm-list PEERING-LOCAL delete", name)
		require.Contains(t, maps[1].Entries, "set comm-list PEERING-LOCAL delete", name)
	}
}

func TestPeeringExport(t *testing.T) {
	c := &Conf{Ports: Ports{Vrfs: Vrfs{"Vrf30": {}}}}
	require.Nil(t, c.PeeringExport())

	c.Ports.Vrfs["Vrf30"].RouteExchange = &RouteExchange{}
	require.Equal(t, &PeeringExport{
		CommunityLists: []CommunityList{{Name: "PEERING-LOCAL", Community: "64999:2"}},
		RouteMaps: []RouteMap{
			{Name: "PEERING-EXPORT-PEER", Policy: "permit", Order: 10, Entries: []string{"set comm-list PEERING-LOCAL delete"}},
			{Name: "PEERING-EXPORT-PRIVATE", Policy: "permit", Order: 10, Entries: []string{"match community PEERING-LOCAL", "set comm-list PEERING-LOCAL delete"}},
		},
	}, c.PeeringExport())
}

func TestFillPeerings_DefaultRouteIsExact(t *testing.T) {
	c := &Conf{
		Ports:    Ports{Vrfs: Vrfs{"Vrf30": {VNI: 30, Neighbors: []string{"Ethernet0"}, Cidrs: []string{"10.30.0.0/24", "212.1.1.4/32"}}}},
		Peerings: []Peering{{Vrf: "Vrf30", Prefixes: []string{"212.1.1.4/32"}, PeerVrf: "Vrf104009", PeerPrefixes: []string{"212.1.1.0/24", "0.0.0.0/0"}}},
	}
	require.NoError(t, c.FillRouteMapsAndIPPrefixLists())
	require.NoError(t, c.FillPeerings())

	var specs []string
	for _, l := range c.Ports.Vrfs["Vrf30"].RouteExchange.IPPrefixLists {
		specs = append(specs, l.Spec)
	}
	// "0.0.0.0/0 le 32" would also import the routes of other private networks that are peered with the internet
	require.Equal(t, []string{"permit 0.0.0.0/0", "permit 212.1.1.0/24 le 32"}, specs)
}

func TestFillPeerings_AddressFamilyWithoutFilterIsNotEnabled(t *testing.T) {
	c := &Conf{
		Ports: Ports{Vrfs: Vrfs{"Vrf30": {VNI: 30, Neighbors: []string{"Ethernet0"}, Cidrs: []string{"10.30.0.0/24"}}}},
		Peerings: []Peering{{
			Vrf: "Vrf30", Prefixes: []string{"10.30.0.0/24", "2001:db8:30::/64"},
			PeerVrf: "Vrf20", PeerPrefixes: []string{"10.20.0.0/24", "2001:db8:20::/64"},
		}},
	}
	require.NoError(t, c.FillRouteMapsAndIPPrefixLists())
	require.NoError(t, c.FillPeerings())

	require.False(t, c.Ports.Vrfs["Vrf30"].Has6, "machines could announce any IPv6 prefix")
	require.Empty(t, c.Ports.Vrfs["Vrf30"].RouteExchange.Import6)
	require.Empty(t, c.Ports.Vrfs["Vrf20"].RouteExchange.Import6)
}

func TestPreviousConfFromVrfs(t *testing.T) {
	cfg := &Conf{Ports: Ports{Vrfs: Vrfs{"Vrf30": {VNI: 30}}}}

	require.Nil(t, cfg.EndRemovedPeerings(PreviousConfFromVrfs(nil)))
	require.Nil(t, cfg.EndRemovedPeerings(PreviousConfFromVrfs([]string{"default", "Vrf30"})), "no vrf is removed")

	got := cfg.EndRemovedPeerings(PreviousConfFromVrfs([]string{"Vrf20", "Vrf30"}))
	require.Equal(t, Vrfs{"Vrf20": {VNI: 20, Has4: true, Has6: true}, "Vrf30": {VNI: 30}}, got.Ports.Vrfs)
}

func TestEndRemovedPeerings(t *testing.T) {
	newConf := func(peerings ...Peering) *Conf {
		c := &Conf{Ports: Ports{Vrfs: Vrfs{"Vrf30": {VNI: 30, Neighbors: []string{"Ethernet0"}, Cidrs: []string{"10.30.0.0/24"}}}}, Peerings: peerings}
		require.NoError(t, c.FillRouteMapsAndIPPrefixLists())
		require.NoError(t, c.FillPeerings())
		return c
	}
	with := newConf(Peering{Vrf: "Vrf30", Prefixes: []string{"10.30.0.0/24"}, PeerVrf: "Vrf20", PeerPrefixes: []string{"10.20.0.0/24"}})
	without := newConf()

	require.Nil(t, without.EndRemovedPeerings(nil), "first config")
	require.Nil(t, with.EndRemovedPeerings(without), "peering added")
	require.Nil(t, with.EndRemovedPeerings(with), "nothing changed")

	got := without.EndRemovedPeerings(with)
	require.NotNil(t, got)
	require.Len(t, got.Ports.Vrfs, 2)
	require.Equal(t, uint32(20), got.Ports.Vrfs["Vrf20"].VNI)
	require.Nil(t, got.Ports.Vrfs["Vrf20"].RouteExchange)
	require.Nil(t, got.Ports.Vrfs["Vrf30"].RouteExchange)
	require.Len(t, without.Ports.Vrfs, 1, "the new config must not change")
	require.NotNil(t, with.Ports.Vrfs["Vrf20"].RouteExchange, "the previous config must not change")

	// the last machine of the private network is gone, but the peered network still has machines
	storageOnly := &Conf{Ports: Ports{Vrfs: Vrfs{"Vrf20": {VNI: 20, Neighbors: []string{"Ethernet1"}}}}}
	got = storageOnly.EndRemovedPeerings(with)
	require.Contains(t, got.Ports.Vrfs, "Vrf30")
	require.Empty(t, got.Ports.Vrfs["Vrf30"].Neighbors)
}
