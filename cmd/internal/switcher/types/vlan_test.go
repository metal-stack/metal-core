package types

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/metal-stack/metal-core/cmd/internal/vlan"
)

func TestFillVLANIDsIsStable(t *testing.T) {
	fill := func(m vlan.Mapping) map[string]uint16 {
		c := &Conf{Ports: Ports{Vrfs: Vrfs{"Vrf20": {VNI: 20}, "Vrf30": {VNI: 30}, "Vrf31": {VNI: 31}, "Vrf40": {VNI: 40}}}}
		require.NoError(t, c.FillVLANIDs(m))
		ids := map[string]uint16{}
		for name, vrf := range c.Ports.Vrfs {
			ids[name] = vrf.VLANID
		}
		return ids
	}

	want := map[string]uint16{"Vrf20": 1001, "Vrf30": 1002, "Vrf31": 1003, "Vrf40": 1004}
	for range 20 {
		require.Equal(t, want, fill(vlan.Mapping{}))
		// only a part of the VRFs has arrived in the kernel
		require.Equal(t, want, fill(vlan.Mapping{1003: 31}))
	}
}
