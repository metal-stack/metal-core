package redis

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/metal-stack/metal-core/cmd/internal/switcher/sonic/db"
	"github.com/metal-stack/metal-core/cmd/internal/switcher/sonic/db/test"
	"github.com/metal-stack/metal-core/cmd/internal/switcher/types"
	"github.com/stretchr/testify/require"
)

type stubASIC struct {
	notRoutedErr   error
	notRoutedCalls []string
}

func (s *stubASIC) EnsureNotRouted(_ context.Context, interfaceName string) error {
	s.notRoutedCalls = append(s.notRoutedCalls, interfaceName)
	return s.notRoutedErr
}

func (s *stubASIC) EnsureNotBridged(_ context.Context, _ string) error {
	return nil
}

func TestVrfPortMoves(t *testing.T) {
	for _, tt := range []struct {
		name, from, to, initMTU, wantMTU string
		firewall                         bool
	}{
		{name: "tenant to tenant", from: "Vrf100", to: "Vrf200", initMTU: "9000", wantMTU: "9000"},
		{name: "default to tenant", to: "Vrf200", initMTU: "9216", wantMTU: "9000"},
		{name: "tenant to firewall", from: "Vrf100", firewall: true, initMTU: "9000", wantMTU: "9216"},
		{name: "same tenant", from: "Vrf100", to: "Vrf100", initMTU: "9000", wantMTU: "9000"},
		{name: "same default", firewall: true, initMTU: "9216", wantMTU: "9216"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fields := test.StringMap{"ipv6_use_link_local_only": "enable"}
			if tt.from != "" {
				fields["vrf_name"] = tt.from
			}
			a := newTestApplier(t, test.StringMap{
				"PORT": test.StringMap{"Ethernet0": test.StringMap{"admin_status": "up", "mtu": tt.initMTU}},
				"INTERFACE": test.StringMap{
					"Ethernet0":            fields,
					"Ethernet0|fd00::1/64": "NULL",
					"Ethernet4":            test.StringMap{"vrf_name": "Vrf300", "ipv6_use_link_local_only": "enable"},
				},
			})
			if tt.firewall {
				require.NoError(t, a.configureFirewallPort(t.Context(), "Ethernet0", types.PortStatusUp))
			} else {
				require.NoError(t, a.configureVrfNeighbor(t.Context(), "Ethernet0", tt.to, types.PortStatusUp))
			}
			a.refresh(t)
			require.Equal(t, tt.to, a.config["INTERFACE|Ethernet0"]["vrf_name"])
			require.Equal(t, "enable", a.config["INTERFACE|Ethernet0"]["ipv6_use_link_local_only"])
			if tt.from == tt.to {
				require.Contains(t, a.config, "INTERFACE|Ethernet0|fd00::1/64", "same VRF must not tear down the interface")
			} else {
				require.NotContains(t, a.config, "INTERFACE|Ethernet0|fd00::1/64", "VRF moves must remove old addresses")
			}
			require.Equal(t, tt.wantMTU, a.config["PORT|Ethernet0"]["mtu"])
			require.Equal(t, map[string]string{"vrf_name": "Vrf300", "ipv6_use_link_local_only": "enable"}, a.config["INTERFACE|Ethernet4"])
		})
	}
}

func TestVrfPortMovesWaitForAsicRelease(t *testing.T) {
	for _, tt := range []struct {
		name, from, to, initMTU, wantMTU string
		firewall                         bool
	}{
		{name: "tenant to tenant", from: "Vrf100", to: "Vrf200", initMTU: "9000", wantMTU: "9000"},
		{name: "default to tenant", to: "Vrf200", initMTU: "9216", wantMTU: "9000"},
		{name: "tenant to firewall", from: "Vrf100", firewall: true, initMTU: "9000", wantMTU: "9216"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fields := test.StringMap{"ipv6_use_link_local_only": "enable"}
			if tt.from != "" {
				fields["vrf_name"] = tt.from
			}
			a := newTestApplier(t, test.StringMap{
				"PORT": test.StringMap{"Ethernet0": test.StringMap{"admin_status": "up", "mtu": tt.initMTU}},
				"INTERFACE": test.StringMap{
					"Ethernet0":            fields,
					"Ethernet0|fd00::1/64": "NULL",
				},
			})
			ctx := t.Context()
			const oid = db.OID("oid:0x6000000000001")
			key := db.Key{"ASIC_STATE", "SAI_OBJECT_TYPE_ROUTER_INTERFACE", string(oid)}
			a.rifOidMap = map[string]db.OID{"Ethernet0": oid}
			require.NoError(t, a.asicClient.HSet(ctx, key, db.Val{"SAI_ROUTER_INTERFACE_ATTR_TYPE": "SAI_ROUTER_INTERFACE_TYPE_PORT"}))

			done := make(chan error, 1)
			go func() {
				if tt.firewall {
					done <- a.configureFirewallPort(ctx, "Ethernet0", types.PortStatusUp)
					return
				}
				done <- a.configureVrfNeighbor(ctx, "Ethernet0", tt.to, types.PortStatusUp)
			}()

			require.Eventually(t, func() bool {
				return !a.server.DB(4).Exists("INTERFACE|Ethernet0")
			}, time.Second, time.Millisecond)

			select {
			case err := <-done:
				t.Fatalf("vrf move returned before the old ASIC router interface was removed: %v", err)
			case <-time.After(150 * time.Millisecond):
			}
			require.False(t, a.server.DB(4).Exists("INTERFACE|Ethernet0"), "interface must not be recreated before ASIC release")

			require.NoError(t, a.asicClient.Del(ctx, key))
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(2 * time.Second):
				t.Fatal("vrf move did not finish after removing the old ASIC router interface")
			}

			a.refresh(t)
			require.Equal(t, tt.to, a.config["INTERFACE|Ethernet0"]["vrf_name"])
			require.Equal(t, "enable", a.config["INTERFACE|Ethernet0"]["ipv6_use_link_local_only"])
			require.NotContains(t, a.config, "INTERFACE|Ethernet0|fd00::1/64")
			require.Equal(t, tt.wantMTU, a.config["PORT|Ethernet0"]["mtu"])
		})
	}
}

func TestVrfMoveTeardownErrorAbortsReconfiguration(t *testing.T) {
	for _, tt := range []struct {
		name, from, to, initMTU string
		firewall                bool
	}{
		{name: "tenant to tenant", from: "Vrf100", to: "Vrf200", initMTU: "9000"},
		{name: "default to tenant", to: "Vrf200", initMTU: "9216"},
		{name: "tenant to firewall", from: "Vrf100", firewall: true, initMTU: "9000"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fields := test.StringMap{"ipv6_use_link_local_only": "enable"}
			if tt.from != "" {
				fields["vrf_name"] = tt.from
			}
			a := newTestApplier(t, test.StringMap{
				"PORT": test.StringMap{"Ethernet0": test.StringMap{"admin_status": "up", "mtu": tt.initMTU}},
				"INTERFACE": test.StringMap{
					"Ethernet0":            fields,
					"Ethernet0|fd00::1/64": "NULL",
				},
			})
			stub := &stubASIC{notRoutedErr: errors.New("injected teardown failure")}
			a.asic = stub

			var err error
			if tt.firewall {
				err = a.configureFirewallPort(t.Context(), "Ethernet0", types.PortStatusUp)
			} else {
				err = a.configureVrfNeighbor(t.Context(), "Ethernet0", tt.to, types.PortStatusUp)
			}
			require.ErrorIs(t, err, stub.notRoutedErr)
			require.Equal(t, []string{"Ethernet0"}, stub.notRoutedCalls)

			a.refresh(t)
			require.Equal(t, tt.from, a.config["INTERFACE|Ethernet0"]["vrf_name"])
			require.Contains(t, a.config, "INTERFACE|Ethernet0|fd00::1/64")
			require.Equal(t, tt.initMTU, a.config["PORT|Ethernet0"]["mtu"])
		})
	}
}

func TestVrfMoveReadErrorPreservesMembership(t *testing.T) {
	for _, tt := range []struct {
		name string
		call func(ctx context.Context, a *testApplier) error
	}{
		{
			name: "ensureInterfaceIsVrfMember",
			call: func(ctx context.Context, a *testApplier) error {
				return a.ensureInterfaceIsVrfMember(ctx, "Ethernet0", "Vrf200")
			},
		},
		{
			name: "ensureNotVrfMember",
			call: func(ctx context.Context, a *testApplier) error {
				return a.ensureNotVrfMember(ctx, "Ethernet0")
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := newTestApplier(t, test.StringMap{"INTERFACE": test.StringMap{
				"Ethernet0":            test.StringMap{"vrf_name": "Vrf100"},
				"Ethernet0|fd00::1/64": "NULL",
			}})
			a.server.SetError("ERR injected read failure")
			err := tt.call(t.Context(), a)
			a.server.SetError("")
			require.ErrorContains(t, err, "could not retrieve vrf membership")
			a.refresh(t)
			require.Equal(t, "Vrf100", a.config["INTERFACE|Ethernet0"]["vrf_name"])
			require.Contains(t, a.config, "INTERFACE|Ethernet0|fd00::1/64")
		})
	}
}

func TestEnsureInterfaceIsVrfMemberRejectsEmptyVrf(t *testing.T) {
	a := newTestApplier(t, test.StringMap{"INTERFACE": test.StringMap{
		"Ethernet0": test.StringMap{"vrf_name": "Vrf100"},
	}})
	err := a.ensureInterfaceIsVrfMember(t.Context(), "Ethernet0", "")
	require.ErrorContains(t, err, "empty vrf")
	a.refresh(t)
	require.Equal(t, "Vrf100", a.config["INTERFACE|Ethernet0"]["vrf_name"])
}
