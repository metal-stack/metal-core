package sonic

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	godbus "github.com/godbus/dbus/v5"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"

	"github.com/metal-stack/metal-core/cmd/internal/switcher/types"
	"github.com/metal-stack/metal-core/cmd/internal/vlan"
)

func vrfTestConf() *types.Conf {
	return &types.Conf{Ports: types.Ports{Vrfs: types.Vrfs{
		"Vrf30": {VNI: 30, VLANID: 1001, Neighbors: []string{"Ethernet0"}},
		"Vrf20": {VNI: 20, VLANID: 1002},
	}}}
}

func completeKernel() *kernelVrfs {
	return &kernelVrfs{
		vlanInterfaces: map[string]string{"Vlan1001": "Vrf30", "Vlan1002": "Vrf20"},
		vnis:           vlan.Mapping{1001: 30, 1002: 20},
	}
}

func completeFrr() []frrVrf {
	return []frrVrf{
		{Vrf: "Vrf20", VNI: 20, VlanInterface: "Vlan1002", State: "Up"},
		{Vrf: "Vrf30", VNI: 30, VlanInterface: "Vlan1001", State: "Up"},
	}
}

// fakeSwitch counts the calls and returns the results one after another, the last one is repeated.
type fakeSwitch struct {
	kernel                           []*kernelVrfs
	frr                              [][]frrVrf
	frrErr                           error
	kernelReads, frrReads, frrReload int
	// frrAfterReload is returned after a reload if it is set
	frrAfterReload []frrVrf
}

func (f *fakeSwitch) checker() *vrfChecker {
	return &vrfChecker{
		log: slog.New(slog.DiscardHandler),
		readKernel: func() (*kernelVrfs, error) {
			k := f.kernel[min(f.kernelReads, len(f.kernel)-1)]
			f.kernelReads++
			return k, nil
		},
		readFrr: func(context.Context) ([]frrVrf, error) {
			defer func() { f.frrReads++ }()
			if f.frrErr != nil {
				return nil, f.frrErr
			}
			if f.frrReload > 0 && f.frrAfterReload != nil {
				return f.frrAfterReload, nil
			}
			return f.frr[min(f.frrReads, len(f.frr)-1)], nil
		},
		reload: func(context.Context) error {
			f.frrReload++
			return nil
		},
		interval:      time.Millisecond,
		kernelTimeout: 20 * time.Millisecond,
		frrTimeout:    20 * time.Millisecond,
	}
}

func TestWaitForKernel(t *testing.T) {
	t.Run("waits until the vrf, vlan interface and vxlan mapping exist", func(t *testing.T) {
		withoutVrf := completeKernel()
		withoutVrf.vlanInterfaces["Vlan1002"] = ""
		withoutVni := completeKernel()
		delete(withoutVni.vnis, 1002)
		f := &fakeSwitch{kernel: []*kernelVrfs{{}, withoutVrf, withoutVni, completeKernel()}}
		c := f.checker()
		c.kernelTimeout = 10 * time.Second

		require.NoError(t, c.waitForKernel(t.Context(), vrfTestConf()))
		require.Equal(t, 4, f.kernelReads)
	})

	t.Run("reports missing parts and waits only once for the same config", func(t *testing.T) {
		incomplete := completeKernel()
		delete(incomplete.vlanInterfaces, "Vlan1002")
		delete(incomplete.vnis, 1002)
		f := &fakeSwitch{kernel: []*kernelVrfs{incomplete}}
		c := f.checker()

		err := c.waitForKernel(t.Context(), vrfTestConf())
		require.ErrorContains(t, err, "vlan interface Vlan1002 of vrf Vrf20 does not exist")
		require.ErrorContains(t, err, "vxlan mapping of vlan 1002 to vni 20 of vrf Vrf20 does not exist")
		require.NotContains(t, err.Error(), "Vrf30")
		require.Greater(t, f.kernelReads, 1)

		f.kernelReads = 0
		require.Error(t, c.waitForKernel(t.Context(), vrfTestConf()))
		require.Equal(t, 1, f.kernelReads)

		changed := vrfTestConf()
		changed.Ports.Vrfs["Vrf30"].Neighbors = []string{"Ethernet0", "Ethernet1"}
		f.kernelReads = 0
		require.Error(t, c.waitForKernel(t.Context(), changed))
		require.Greater(t, f.kernelReads, 1)
	})

	t.Run("wrong vrf or vni", func(t *testing.T) {
		wrong := completeKernel()
		wrong.vlanInterfaces["Vlan1001"] = "Vrf20"
		wrong.vnis[1002] = 30
		err := wrong.check(vrfTestConf().Ports.Vrfs)
		require.ErrorContains(t, err, `vlan interface Vlan1001 is in vrf "Vrf20" instead of Vrf30`)
		require.ErrorContains(t, err, "vxlan mapping of vlan 1002 to vni 20")
	})

	t.Run("stops when the context is done", func(t *testing.T) {
		f := &fakeSwitch{kernel: []*kernelVrfs{{}}}
		c := f.checker()
		c.kernelTimeout, c.interval = time.Hour, time.Minute
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		require.ErrorIs(t, c.waitForKernel(ctx, vrfTestConf()), context.Canceled)
	})
}

func TestVerifyFrr(t *testing.T) {
	kernel := []*kernelVrfs{completeKernel()}
	missing := completeFrr()[1:]

	t.Run("checks only once if everything is fine", func(t *testing.T) {
		f := &fakeSwitch{kernel: kernel, frr: [][]frrVrf{missing, completeFrr()}}
		c := f.checker()
		c.frrTimeout = 10 * time.Second
		for range 2 {
			require.NoError(t, c.waitForKernel(t.Context(), vrfTestConf()))
			require.NoError(t, c.verifyFrr(t.Context(), vrfTestConf()))
		}
		require.Equal(t, 2, f.frrReads)
		require.Zero(t, f.frrReload)

		changed := vrfTestConf()
		delete(changed.Ports.Vrfs, "Vrf20")
		require.NoError(t, c.waitForKernel(t.Context(), changed))
		require.NoError(t, c.verifyFrr(t.Context(), changed))
		require.Equal(t, 3, f.frrReads)
	})

	t.Run("reloads again if a vrf is missing", func(t *testing.T) {
		f := &fakeSwitch{kernel: kernel, frr: [][]frrVrf{missing}, frrAfterReload: completeFrr()}
		require.NoError(t, f.checker().verifyFrr(t.Context(), vrfTestConf()))
		require.Equal(t, 1, f.frrReload)
	})

	t.Run("limits the reloads but still reports the error", func(t *testing.T) {
		f := &fakeSwitch{kernel: kernel, frr: [][]frrVrf{missing}}
		c := f.checker()
		for range maxReloads + 2 {
			require.NoError(t, c.waitForKernel(t.Context(), vrfTestConf()))
			require.ErrorContains(t, c.verifyFrr(t.Context(), vrfTestConf()), "vrf Vrf20 with vni 20 is missing")
		}
		require.Equal(t, maxReloads, f.frrReload)
	})

	t.Run("a reload does not fix a wrong vlan interface", func(t *testing.T) {
		wrong := completeFrr()
		wrong[0].VlanInterface = "None"
		f := &fakeSwitch{kernel: kernel, frr: [][]frrVrf{wrong}}
		require.ErrorContains(t, f.checker().verifyFrr(t.Context(), vrfTestConf()), "vni 20 of vrf Vrf20 is attached to vlan interface None instead of Vlan1002")
		require.Zero(t, f.frrReload)
	})

	t.Run("service is not installed", func(t *testing.T) {
		f := &fakeSwitch{kernel: kernel, frrErr: errFrrVrfVniServiceMissing}
		c := f.checker()
		require.NoError(t, c.verifyFrr(t.Context(), vrfTestConf()))
		require.NoError(t, c.verifyFrr(t.Context(), vrfTestConf()))
		require.Equal(t, 1, f.frrReads)
	})

	t.Run("state cannot be read", func(t *testing.T) {
		f := &fakeSwitch{kernel: kernel, frrErr: errors.New("start failed")}
		require.ErrorContains(t, f.checker().verifyFrr(t.Context(), vrfTestConf()), "start failed")
		require.Zero(t, f.frrReload)
	})
}

func TestVlanInterfacesByVrf(t *testing.T) {
	attrs := func(name string, index, master int) netlink.LinkAttrs {
		return netlink.LinkAttrs{Name: name, Index: index, MasterIndex: master}
	}
	links := []netlink.Link{
		&netlink.Vlan{LinkAttrs: attrs("Vlan1001", 5, 7)},
		&netlink.Vlan{LinkAttrs: attrs("Vlan4000", 6, 0)},
		&netlink.Vrf{LinkAttrs: attrs("Vrf30", 7, 0)},
		&netlink.Vxlan{LinkAttrs: attrs("vtep-1001", 8, 9), VxlanId: 30},
	}
	require.Equal(t, map[string]string{"Vlan1001": "Vrf30", "Vlan4000": ""}, vlanInterfacesByVrf(links))
}

func TestParseFrrVrfs(t *testing.T) {
	vrfs, err := parseFrrVrfs([]byte(`{"vrfs":[{"vrf":"Vrf20","vni":20,"vxlanIntf":"vtep-1002","sviIntf":"Vlan1002","state":"Up","routerMac":"16:d0:a1:64:8c:30"}]}`))
	require.NoError(t, err)
	require.Equal(t, completeFrr()[:1], vrfs)

	vrfs, err = parseFrrVrfs([]byte("{}"))
	require.NoError(t, err)
	require.Empty(t, vrfs)

	_, err = parseFrrVrfs([]byte("% error"))
	require.Error(t, err)
}

func TestIsNoSuchUnit(t *testing.T) {
	require.True(t, isNoSuchUnit(fmt.Errorf("wrapped: %w", godbus.Error{Name: "org.freedesktop.systemd1.NoSuchUnit"})))
	require.False(t, isNoSuchUnit(godbus.Error{Name: "org.freedesktop.DBus.Error.AccessDenied"}))
	require.False(t, isNoSuchUnit(errors.New("failed")))
}
