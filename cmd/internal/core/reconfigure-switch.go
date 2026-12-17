package core

import (
	"context"
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/vishvananda/netlink"

	"github.com/metal-stack/metal-core/cmd/internal/frr"
	"github.com/metal-stack/metal-core/cmd/internal/switcher/types"
	"github.com/metal-stack/metal-core/cmd/internal/vlan"
	sw "github.com/metal-stack/metal-go/api/client/switch_operations"
	"github.com/metal-stack/metal-go/api/models"
	"github.com/metal-stack/metal-lib/pkg/pointer"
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

// reconfigureAndNotify runs a single reconfiguration cycle and reports the result to the metal-api.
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

	params := sw.NewNotifySwitchParams()
	params.ID = host
	ns := elapsed.Nanoseconds()
	nr := &models.V1SwitchNotifyRequest{
		SyncDuration:  &ns,
		PortStates:    make(map[string]string),
		BgpPortStates: make(map[string]models.V1SwitchBGPPortState),
	}
	if err != nil {
		errStr := err.Error()
		nr.Error = &errStr
		c.log.Error("reconfiguration failed", "error", err)
		c.metrics.CountError("switch-reconfiguration")
	} else {
		c.log.Info("reconfiguration succeeded")
	}

	var nics []*models.V1SwitchNic
	if s != nil {
		nics = s.Nics
	}

	links, err := getLinkStates()
	if err != nil {
		c.log.Error("could not get link states", "error", err)
		c.metrics.CountError("switch-reconfiguration")
	}
	for _, n := range nics {
		if n == nil || n.Name == nil {
			c.log.Error("could not check if link is up", "nic", n)
			c.metrics.CountError("switch-reconfiguration")
			continue
		}
		isup, err := links.isUp(*n.Name)
		if err != nil {
			c.log.Error("could not check if link is up", "error", err, "nicname", *n.Name)
			nr.PortStates[*n.Name] = models.V1SwitchNicActualUNKNOWN
			c.metrics.CountError("switch-reconfiguration")
			continue
		}
		if isup {
			nr.PortStates[*n.Name] = models.V1SwitchNicActualUP
		} else {
			nr.PortStates[*n.Name] = models.V1SwitchNicActualDOWN
		}
	}

	if c.bgpNeighborStateFile != "" {
		bgpportstates, err := frr.GetBGPStates(c.bgpNeighborStateFile)
		if err != nil {
			c.log.Error("could not get BGP states", "error", err)
			c.metrics.CountError("switch-reconfiguration")
		}
		nr.BgpPortStates = bgpportstates
	}

	params.Body = nr
	_, err = c.driver.SwitchOperations().NotifySwitch(params, nil)
	if err != nil {
		c.log.Error("notification about switch reconfiguration failed", "error", err)
		c.metrics.CountError("reconfiguration-notification")
	}
}

func (c *Core) reconfigureSwitch(ctx context.Context, switchName string) (*models.V1SwitchResponse, error) {
	params := sw.NewFindSwitchParams()
	params.ID = switchName
	params.Context = ctx
	fsr, err := c.driver.SwitchOperations().FindSwitch(params, nil)
	if err != nil {
		return nil, fmt.Errorf("could not fetch switch from metal-api: %w", err)
	}

	s := fsr.Payload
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

func (c *Core) buildSwitcherConfig(s *models.V1SwitchResponse) (*types.Conf, error) {
	asn64, err := strconv.ParseUint(c.asn, 10, 32)
	if err != nil {
		return nil, err
	}
	if c.pxeVlanID >= vlan.VlanIDMin && c.pxeVlanID <= vlan.VlanIDMax {
		return nil, fmt.Errorf("configured PXE VLAN ID is in the reserved area of %d, %d", vlan.VlanIDMin, vlan.VlanIDMax)
	}

	switcherConfig := &types.Conf{
		Name:                 s.Name,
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
		Vrfs:          map[string]*types.Vrf{},
		Firewalls:     map[string]*types.Firewall{},
		AdminStatus:   map[string]types.PortStatus{},
	}

	for _, nic := range s.Nics {
		if nic == nil {
			continue
		}

		port := pointer.SafeDeref(nic.Name)
		if slices.Contains(p.Underlay, port) {
			continue
		}

		adminStatus := types.PortStatus(strings.ToLower(nic.AdminStatus))
		if adminStatus == types.PortStatusDown || adminStatus == types.PortStatusUp {
			p.AdminStatus[port] = types.PortStatus(adminStatus)
		}

		if slices.Contains(c.additionalBridgePorts, port) {
			continue
		}

		if nic.Vrf == "" {
			if !slices.Contains(p.Unprovisioned, port) {
				p.Unprovisioned = append(p.Unprovisioned, port)
			}
			continue
		}

		if nic.Vrf == "default" {
			fw := &types.Firewall{
				Port: port,
			}
			if nic.Filter != nil {
				fw.Vnis = nic.Filter.Vnis
				fw.Cidrs = nic.Filter.Cidrs
			}
			p.Firewalls[port] = fw
			continue
		}

		vrf := &types.Vrf{}
		if v, has := p.Vrfs[nic.Vrf]; has {
			vrf = v
		}
		vni64, err := strconv.ParseUint(strings.TrimPrefix(nic.Vrf, "vrf"), 10, 32)
		if err != nil {
			return nil, err
		}
		vrf.VNI = uint32(vni64) // nolint:gosec
		vrf.Neighbors = append(vrf.Neighbors, port)
		if nic.Filter != nil {
			vrf.Cidrs = nic.Filter.Cidrs
		}
		p.Vrfs[nic.Vrf] = vrf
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

// linkStates is a snapshot of all network interfaces, telling by interface name if the link is up.
type linkStates map[string]bool

// getLinkStates reads the link states of all network interfaces at once.
//
// Do not use net.InterfaceByName for querying multiple interfaces, because it dumps all interfaces
// from the kernel for every single lookup.
func getLinkStates() (linkStates, error) {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("cannot query interfaces: %w", err)
	}

	links := make(linkStates, len(ifs))
	for _, nic := range ifs {
		links[nic.Name] = nic.Flags&net.FlagRunning != 0
	}
	return links, nil
}

// isUp returns whether the link of the given interface is up. An error is returned if the interface
// is not part of the snapshot.
func (l linkStates) isUp(nicname string) (bool, error) {
	up, ok := l[nicname]
	if !ok {
		return false, fmt.Errorf("no link state for interface %q", nicname)
	}
	return up, nil
}
