package types

import (
	"cmp"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

const (
	// communityLocal marks routes learned from the machines of a private network connected to this switch.
	// Only these routes are announced in the VRF of the private network and imported by peered networks.
	// It is only valid on this switch and removed when a route is announced through EVPN.
	//
	// The AS path cannot be used instead, because the routes of a firewall connected to this switch look the same as the ones of a machine.
	communityLocal = "64999:2"
	// peeringLocalPreference makes the direct path win over the path through a firewall.
	peeringLocalPreference = 200

	removeLocalCommunity = "set comm-list " + communityListLocal + " delete"

	communityListLocal = "PEERING-LOCAL"
	// exportRouteMapPrivate is used for the VRFs of private networks. Routes imported from peered networks must not be announced again,
	// otherwise the leaves of the private network would attract the traffic of each other.
	exportRouteMapPrivate = "PEERING-EXPORT-PRIVATE"
	// exportRouteMapPeer is used for the VRFs of peered networks, which announce all of their routes.
	exportRouteMapPeer = "PEERING-EXPORT-PEER"
)

type (
	// Peering connects the VRF of a private network directly with the VRF of another network, without a firewall in between (MEP-21).
	Peering struct {
		// Vrf of the private network.
		Vrf string
		// Prefixes the private network announces to the peered network.
		Prefixes []string
		// PeerVrf is the VRF of the peered network.
		PeerVrf string
		// PeerPrefixes the private network imports from the peered network. A default route only matches the default route itself.
		PeerPrefixes []string
	}

	// RouteExchange describes the routes a VRF imports from other VRFs of this switch.
	RouteExchange struct {
		Filter
		// Import4 and Import6 are the VRFs to import routes of the address family from.
		Import4 []string
		Import6 []string
		// ExportRouteMap is the name of the route map for the routes that are announced through EVPN.
		ExportRouteMap string
	}

	peeringImport struct {
		from *Vrf
		name string
		// onlyLocal is set for the VRF of the peered network. It only imports the routes of the machines at this switch,
		// because every switch announces its own machines there.
		onlyLocal bool
		prefixes  []string
	}
)

// FillPeerings adds the route exchange of the peerings to the VRFs and creates the VRFs of peered networks that have no machines at this switch.
// It has to be called after FillRouteMapsAndIPPrefixLists.
//
// Routes are only exchanged on switches with machines of the private network, other peerings are skipped.
func (c *Conf) FillPeerings() error {
	imports := map[string][]*peeringImport{}

	for _, p := range c.Peerings {
		own, ok := c.Ports.Vrfs[p.Vrf]
		if !ok || len(own.Neighbors) == 0 || p.Vrf == p.PeerVrf {
			continue
		}

		for _, prefix := range slices.Concat(p.Prefixes, p.PeerPrefixes) {
			if _, err := netip.ParsePrefix(prefix); err != nil {
				return fmt.Errorf("invalid prefix in peering of %s with %s: %w", p.Vrf, p.PeerVrf, err)
			}
		}

		peer, ok := c.Ports.Vrfs[p.PeerVrf]
		if !ok {
			vni, err := vniFromVrfName(p.PeerVrf)
			if err != nil {
				return fmt.Errorf("invalid peering of %s: %w", p.Vrf, err)
			}
			peer = &Vrf{VNI: vni}
			c.Ports.Vrfs[p.PeerVrf] = peer
		}
		if len(peer.Neighbors) == 0 {
			// With machines, the address families depend on the filter for their routes. They must not be enabled without one.
			byAf := cidrsByAddressfamily(p.PeerPrefixes)
			peer.Has4 = peer.Has4 || len(byAf.ipv4Cidrs) > 0
			peer.Has6 = peer.Has6 || len(byAf.ipv6Cidrs) > 0
		}

		imports[p.Vrf] = addImport(imports[p.Vrf], &peeringImport{from: peer, name: p.PeerVrf, prefixes: p.PeerPrefixes})
		imports[p.PeerVrf] = addImport(imports[p.PeerVrf], &peeringImport{from: own, name: p.Vrf, prefixes: p.Prefixes, onlyLocal: true})
	}

	for name, vrfImports := range imports {
		// the order of the peerings must not change the configuration
		slices.SortFunc(vrfImports, func(a, b *peeringImport) int {
			if a.from.VNI != b.from.VNI {
				return cmp.Compare(a.from.VNI, b.from.VNI)
			}
			if a.onlyLocal {
				return -1
			}
			return 1
		})
		c.Ports.Vrfs[name].fillRouteExchange(name, vrfImports)
	}

	return nil
}

// addImport adds the prefixes to an existing import of the same kind, so that a VRF is not imported twice.
func addImport(imports []*peeringImport, i *peeringImport) []*peeringImport {
	for _, existing := range imports {
		if existing.name == i.name && existing.onlyLocal == i.onlyLocal {
			existing.prefixes = slices.Concat(existing.prefixes, i.prefixes)
			return imports
		}
	}
	return append(imports, i)
}

func (v *Vrf) fillRouteExchange(name string, imports []*peeringImport) {
	exchange := &RouteExchange{ExportRouteMap: exportRouteMapPeer}

	for idx, i := range imports {
		byAf := cidrsByAddressfamily(i.prefixes)
		order := 10 * (idx + 1)
		if v.Has4 && i.from.Has4 && len(byAf.ipv4Cidrs) > 0 {
			exchange.addImport(name+"-import", "ip", order, i, byAf.ipv4Cidrs)
			exchange.Import4 = appendMissing(exchange.Import4, i.name)
		}
		if v.Has6 && i.from.Has6 && len(byAf.ipv6Cidrs) > 0 {
			exchange.addImport(name+"-import6", "ipv6", order, i, byAf.ipv6Cidrs)
			exchange.Import6 = appendMissing(exchange.Import6, i.name)
		}
		if !i.onlyLocal {
			v.markLocalRoutes()
			exchange.ExportRouteMap = exportRouteMapPrivate
		}
	}

	v.RouteExchange = exchange
}

func (e *RouteExchange) addImport(routeMap, af string, order int, i *peeringImport, cidrs []string) {
	prefixList := fmt.Sprintf("%s-%d-prefixes", routeMap, order)
	entries := []string{
		"match source-vrf " + i.name,
		fmt.Sprintf("match %s address prefix-list %s", af, prefixList),
	}
	if i.onlyLocal {
		entries = append(entries, "match community "+communityListLocal)
	} else {
		entries = append(entries,
			fmt.Sprintf("set local-preference %d", peeringLocalPreference),
			// the peered network can be a private network with its own peerings
			removeLocalCommunity,
		)
	}
	e.RouteMaps = append(e.RouteMaps, RouteMap{Name: routeMap, Entries: entries, Policy: "permit", Order: order})

	slices.Sort(cidrs)
	for _, cidr := range slices.Compact(cidrs) {
		prefix := netip.MustParsePrefix(cidr)
		spec := "permit " + cidr
		if prefix.Bits() > 0 {
			spec = fmt.Sprintf("%s le %d", spec, prefix.Addr().BitLen())
		}
		e.IPPrefixLists = append(e.IPPrefixLists, IPPrefixList{AddressFamily: af, Name: prefixList, Spec: spec})
	}
}

// markLocalRoutes adds the community for local routes to the filters for the routes of the machines.
func (v *Vrf) markLocalRoutes() {
	entry := fmt.Sprintf("set community %s additive", communityLocal)
	for i, rm := range v.RouteMaps {
		if !slices.Contains(rm.Entries, entry) {
			v.RouteMaps[i].Entries = append(rm.Entries, entry)
		}
	}
}

// PeeringExport returns the filter for the routes that VRFs with a route exchange announce through EVPN, or nil if there are none.
func (c *Conf) PeeringExport() *PeeringExport {
	for _, v := range c.Ports.Vrfs {
		if v.RouteExchange != nil {
			return &PeeringExport{
				CommunityLists: []CommunityList{
					{Name: communityListLocal, Community: communityLocal},
				},
				RouteMaps: []RouteMap{
					{Name: exportRouteMapPeer, Policy: "permit", Order: 10, Entries: []string{removeLocalCommunity}},
					{Name: exportRouteMapPrivate, Policy: "permit", Order: 10, Entries: []string{"match community " + communityListLocal, removeLocalCommunity}},
				},
			}
		}
	}
	return nil
}

type (
	// PeeringExport is the filter for routes announced through EVPN by VRFs with a route exchange.
	PeeringExport struct {
		CommunityLists []CommunityList
		RouteMaps      []RouteMap
	}

	CommunityList struct {
		Name      string
		Community string
	}
)

// EndRemovedPeerings returns the config that has to be applied to FRR before VRFs of the previous config are removed, or nil if it is not required.
// It still contains the removed VRFs, but they do not exchange routes anymore.
//
// If the import from a VRF is removed in the same reload as the VRF itself, FRR creates an empty BGP instance for the removed VRF.
// With FRR 10.3, this instance does not import any routes when the VRF is created again.
func (c *Conf) EndRemovedPeerings(previous *Conf) *Conf {
	if previous == nil {
		return nil
	}

	vrfs := maps.Clone(c.Ports.Vrfs)
	for name, vrf := range previous.Ports.Vrfs {
		if _, ok := vrfs[name]; ok || vrf.RouteExchange == nil {
			continue
		}
		ended := *vrf
		ended.RouteExchange = nil
		ended.Neighbors = nil
		vrfs[name] = &ended
	}
	if len(vrfs) == len(c.Ports.Vrfs) {
		return nil
	}

	intermediate := *c
	intermediate.Ports.Vrfs = vrfs
	return &intermediate
}

// PreviousConfFromVrfs returns a config for EndRemovedPeerings if only the names of the existing VRFs are known.
// As it is unknown which of them exchange routes, this is assumed for all of them. At worst, FRR is reloaded once more than required.
func PreviousConfFromVrfs(names []string) *Conf {
	c := &Conf{Ports: Ports{Vrfs: Vrfs{}}}
	for _, name := range names {
		vni, err := vniFromVrfName(name)
		if err != nil {
			// not created by metal-core
			continue
		}
		c.Ports.Vrfs[name] = &Vrf{VNI: vni, Has4: true, Has6: true, RouteExchange: &RouteExchange{}}
	}
	return c
}

func appendMissing(s []string, e string) []string {
	if slices.Contains(s, e) {
		return s
	}
	return append(s, e)
}

func vniFromVrfName(name string) (uint32, error) {
	vni, err := strconv.ParseUint(strings.TrimPrefix(strings.ToLower(name), "vrf"), 10, 32)
	if err != nil {
		return 0, fmt.Errorf("unable to get the vni of vrf %q: %w", name, err)
	}
	return uint32(vni), nil
}
