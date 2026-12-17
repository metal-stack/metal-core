package core

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/vishvananda/netlink"
	"google.golang.org/protobuf/types/known/durationpb"

	apiv2 "github.com/metal-stack/api/go/metalstack/api/v2"
	infrav2 "github.com/metal-stack/api/go/metalstack/infra/v2"
	"github.com/metal-stack/metal-core/cmd/internal/frr"
	"github.com/metal-stack/metal-core/cmd/internal/net"
	"github.com/metal-stack/metal-core/cmd/internal/switcher/types"
	"github.com/metal-stack/metal-lib/pkg/pointer"

	"github.com/metal-stack/metal-core/cmd/internal/vlan"
)

func (c *Core) ConstantlyReconfigureSwitch(ctx context.Context, interval, timeout time.Duration) {
	host, _ := os.Hostname()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			c.reconfigureAndNotify(ctx, host, timeout)
		case <-ctx.Done():
			return
		}
	}
}

// reconfigureAndNotify runs a single reconfiguration cycle and reports the result to the metal-apiserver.
//
// This must stay a separate function: deferring the cancel func inside the loop of the caller would
// retain the context of every cycle until shutdown.
func (c *Core) reconfigureAndNotify(ctx context.Context, host string, timeout time.Duration) {
	withTimeout, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	c.log.Info("trigger reconfiguration")
	start := time.Now()
	s, err := c.reconfigureSwitch(withTimeout, host)
	elapsed := time.Since(start)
	c.log.Info("reconfiguration took", "elapsed", elapsed)

	req := &infrav2.SwitchServiceHeartbeatRequest{
		Id:            host,
		Duration:      durationpb.New(time.Duration(elapsed.Nanoseconds())),
		PortStates:    map[string]apiv2.SwitchPortStatus{},
		BgpPortStates: map[string]*apiv2.SwitchBGPPortState{},
	}

	if err != nil {
		req.Error = new(err.Error())
		c.log.Error("reconfiguration failed", "error", err)
		c.metrics.CountError("switch-reconfiguration")
	} else {
		c.log.Info("reconfiguration succeeded")
	}

	var nics []*apiv2.SwitchNic
	if s != nil {
		nics = s.Nics
	}

	linkStates, err := net.GetLinkStates()
	if err != nil {
		c.log.Error("could not get link states", "error", err)
		c.metrics.CountError("switch-reconfiguration")
	}
	for _, nic := range nics {
		if nic == nil {
			continue
		}

		if nic.Name == "" {
			c.log.Error("skipping nic because name is empty", "nic", nic)
			c.metrics.CountError("switch-reconfiguration")
			continue
		}
		status, err := linkStates.Get(nic.Name)
		req.PortStates[nic.Name] = status
		if err != nil {
			c.log.Error("could not check if link is up", "error", err, "nicname", nic.Name)
			c.metrics.CountError("switch-reconfiguration")
		}
	}

	if c.bgpNeighborStateFile != "" {
		bgpportstates, err := frr.GetBGPStates(c.bgpNeighborStateFile)
		if err != nil {
			c.log.Error("could not get BGP states", "error", err)
			c.metrics.CountError("switch-reconfiguration")
		}
		req.BgpPortStates = bgpportstates
	}

	_, err = c.client.Infrav2().Switch().Heartbeat(ctx, req)
	if err != nil {
		c.log.Error("switch heartbeat failed", "error", err)
		c.metrics.CountError("reconfiguration-notification")
	}
}

func (c *Core) reconfigureSwitch(ctx context.Context, hostname string) (*apiv2.Switch, error) {
	req := &infrav2.SwitchServiceGetRequest{
		Id: hostname,
	}

	res, err := c.client.Infrav2().Switch().Get(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch switch: %w", err)
	}

	s := res.Switch
	switchConfig, err := c.buildSwitcherConfig(s)
	if err != nil {
		return nil, fmt.Errorf("could not build switcher config: %w", err)
	}

	err = fillEth0Info(switchConfig, c.managementGateway)
	if err != nil {
		return nil, fmt.Errorf("could not gather information about eth0 nic: %w", err)
	}

	c.log.Debug("assembled new config for switch", "config", switchConfig)
	if !c.enableReconfigureSwitch {
		c.log.Debug("skip config application because of environment setting")
		return s, nil
	}

	err = c.nos.Apply(ctx, switchConfig)
	if err != nil {
		return nil, fmt.Errorf("could not apply switch config: %w", err)
	}

	return s, nil
}

func (c *Core) buildSwitcherConfig(s *apiv2.Switch) (*types.Conf, error) {
	asn64, err := strconv.ParseUint(c.asn, 10, 32)
	if err != nil {
		return nil, err
	}
	if c.pxeVlanID >= vlan.VlanIDMin && c.pxeVlanID <= vlan.VlanIDMax {
		return nil, fmt.Errorf("configured PXE VLAN ID is in the reserved area of %d, %d", vlan.VlanIDMin, vlan.VlanIDMax)
	}

	switcherConfig := &types.Conf{
		Name:                 s.Id,
		LogLevel:             mapLogLevel(c.logLevel),
		ASN:                  uint32(asn64), // nolint:gosec
		Loopback:             c.loopbackIP,
		MetalCoreCIDR:        c.cidr,
		AdditionalBridgeVIDs: c.additionalBridgeVIDs,
		AdditionalMgmtRoutes: c.additionalMgmtRoutes,
		PXEVlanID:            c.pxeVlanID,
		SetSrcLoopback:       c.setSrcLoopback,
	}

	p := types.Ports{
		Underlay:      c.spineUplinks,
		BladePorts:    c.additionalBridgePorts,
		Unprovisioned: []string{},
		Vrfs:          types.Vrfs{},
		Firewalls:     map[string]*types.Firewall{},
		AdminStatus:   map[string]types.PortStatus{},
	}

	for _, nic := range s.Nics {
		if nic == nil {
			continue
		}

		port := nic.Name
		if slices.Contains(p.Underlay, port) {
			continue
		}
		if slices.Contains(c.additionalBridgePorts, port) {
			continue
		}

		adminStatus := pointer.SafeDeref(pointer.SafeDeref(nic.State).Desired)
		switch adminStatus {
		case apiv2.SwitchPortStatus_SWITCH_PORT_STATUS_DOWN:
			p.AdminStatus[port] = types.PortStatusDown
		case apiv2.SwitchPortStatus_SWITCH_PORT_STATUS_UP:
			p.AdminStatus[port] = types.PortStatusUp
		default:
			// noop
		}

		var isStaticNeighbor bool
		for _, vrf := range c.staticVRFs {
			if slices.Contains(vrf.Neighbors, port) {
				isStaticNeighbor = true
			}
		}

		if isStaticNeighbor {
			continue
		}

		if pointer.SafeDeref(nic.Vrf) == "" {
			if !slices.Contains(p.Unprovisioned, port) {
				p.Unprovisioned = append(p.Unprovisioned, port)
			}
			continue
		}

		if pointer.SafeDeref(nic.Vrf) == "default" {
			fw := &types.Firewall{
				Port: port,
			}
			if nic.BgpFilter != nil {
				fw.Vnis = nic.BgpFilter.Vnis
				fw.Cidrs = nic.BgpFilter.Cidrs
			}
			p.Firewalls[port] = fw
			continue
		}

		vrf := &types.Vrf{}
		if v, has := p.Vrfs[pointer.SafeDeref(nic.Vrf)]; has {
			vrf = v
		}

		vni64, err := strconv.ParseUint(strings.TrimPrefix(pointer.SafeDeref(nic.Vrf), "vrf"), 10, 32)
		if err != nil {
			return nil, err
		}
		vrf.VNI = uint32(vni64) // nolint:gosec

		vrf.Neighbors = append(vrf.Neighbors, port)
		if nic.BgpFilter != nil {
			vrf.Cidrs = nic.BgpFilter.Cidrs
		}

		p.Vrfs[pointer.SafeDeref(nic.Vrf)] = vrf
	}

	for name, static := range c.staticVRFs {
		if _, ok := p.Vrfs[name]; !ok {
			p.Vrfs[name] = &types.Vrf{
				VNI:       static.VNI,
				Neighbors: static.Neighbors,
				Cidrs:     static.Cidrs,
			}
			continue
		}

		vrf := p.Vrfs[name]
		vrf.Neighbors = append(vrf.Neighbors, static.Neighbors...)
		vrf.Cidrs = append(vrf.Cidrs, static.Cidrs...)
	}

	switcherConfig.Ports = p
	c.nos.SanitizeConfig(switcherConfig)

	err = switcherConfig.FillRouteMapsAndIPPrefixLists()
	if err != nil {
		return nil, err
	}

	m, err := vlan.ReadMapping()
	if err != nil {
		return nil, err
	}

	err = switcherConfig.FillVLANIDs(m)
	if err != nil {
		return nil, err
	}

	return switcherConfig, nil
}

// mapLogLevel maps the metal-core log level to an appropriate FRR log level
// http://docs.frrouting.org/en/latest/basic.html#clicmd-[no]logsyslog[LEVEL]
func mapLogLevel(level string) string {
	switch strings.ToLower(level) {
	case "debug":
		return "debugging"
	case "info":
		return "informational"
	case "warn":
		return "warnings"
	case "error":
		return "errors"
	default:
		return "warnings"
	}
}

func fillEth0Info(c *types.Conf, gw string) error {
	c.Ports.Eth0 = types.Nic{}
	eth0, err := netlink.LinkByName("eth0")
	if err != nil {
		return err
	}
	addrs, err := netlink.AddrList(eth0, netlink.FAMILY_V4)
	if err != nil {
		return err
	}
	if len(addrs) < 1 {
		return fmt.Errorf("there is no ip address configured at eth0")
	}

	ip := addrs[0].IP
	s, _ := addrs[0].Mask.Size()
	c.Ports.Eth0.AddressCIDR = fmt.Sprintf("%s/%d", ip.String(), s)
	c.Ports.Eth0.Gateway = gw
	return nil
}
