# metal-core

metal-core dynamically reconfigures switches based on the state held in the metal-api. Therefore, it must run on every leaf switch and have control over the configuration files for network interfaces and the routing suite (`/etc/frr/frr.config`) of the switches.

In the PXE-boot process of machines `metal-core` will act as a proxy between API-requests issued by `pixiecore` and the `metal-api`. The `metal-api` will answer with a mini OS (see [metal-hammer](https://github.com/metal-stack/metal-hammer) and [kernel](https://github.com/metal-stack/kernel)).

Besides that, it ensures the proper boot order (IPMI) and monitors their liveliness with [LLDP](https://github.com/metal-stack/go-lldpd)).

## Build

Ensure you have `libpcap-dev` installed.

```bash
make
```

## Static VRFs

Typically, metal-core configures the ports based on information is receives from the API.
Ports that are connected to unprovisioned machines will be added to the PXE VLAN.
Once a machine is allocated the port it is connected to is bound to the tenant VRF of the machine.
You can also add a port to a VRF if the port isn't connected to any registered machine by adding it as a neighbor to a statically configured VRF.
Static VRFs are read from a file read from the `METAL_CORE_STATIC_VRFS_FILE` environment variable.
The file may look like this:

```yaml
# VRF name must be of the form `vrf<VNI>`, where VNI is the VNI of the network.
vrf100:
  # Which ports to add to the VRF.
  neighbors:
    - Ethernet0
  # Which CIDRs to allow from the neighbors.
  cidrs:
    - 10.10.1.0/24
```

Static VRFs can be used to connect external hosts, i.e. hosts that are not registered machines, to a network that is managed by our API.

## Interface Naming on SONiC Switches

On SONiC switches, there are different naming schemas for interfaces.
For example, the first port could be named `Ethernet0`, or it could be `Eth1/1` or something similar.
Additionally, a port can have an alias, which may be the same as its name or it may follow a different naming schema.
If the port is named `Ethernet0` the alias could be `Eth1/1(Port1)`.
But it could also be the other way round.
The defaults for the naming schemas differ across distributions.

These differences wouldn't cause any problems if it weren't for LLDP.
An LLDP message carries two fields to identify the port, `portidsubtype` and `portdescription`.
Depending on the distribution `portidsubtype` will be either the port's name or its alias and `portdescription`, usually, will be the other of the two.
So the metal-core registers its ports at the metal-api which stores the names as `V1SwitchNic.Name` and aliases as `V1SwitchNic.Identifier`.
At the same time, when a machine registers at the metal-api it reports its LLDP neighbors and identifies the neighbors' ports by `portidsubtype` and `portdescription`.
When the metal-api attempts to match the machine's neighbors with the neighboring switches' ports it compares each neighboring switch's `portidsubtype` with all of its Nics' `.Identifier` fields.
But this only works if the port's alias is identical to its `portidsubtype` which, as stated above, is not always the case.

While it is possible to configure `portidsubtype` and `portdescription` via `lldpcli`, this configuration is not persisted.
A simple change of the MTU will restore the defaults.
So this is not a viable solution.

To accommodate all of the possible combinations, there is an `InterfaceNamingSchema` option.
This option has nothing to do with SONiC's `interface-naming`.
It simply tells metal-core how it should report its ports to the metal-api.
It allows the following values.

- `default`: `V1SwitchNic.Name` is the interface name; `V1SwitchNic.Identifier` is the interface alias
- `swap`: name and alias get swapped
- `name`: both `V1SwitchNic.Name` and `V1SwitchNic.Identifier` will be the interface name
- `alias`: both `V1SwitchNic.Name` and `V1SwitchNic.Identifier` will be the interface alias

To determine which of these suits your setup compare the port aliases with the LLDP configuration for `portidsubtype`.
If they match the correct value for `InterfaceNamingSchema` is `default`.
If not, check if `portdescription` matches the alias and `portidsubtype` matches the name.
In that case you can use `swap`.
If you need to have both of the fields to have the same value, use either `name` or `alias`.

## Quirk Profiles on SONiC Switches

SONiC distributions and releases differ in how some things have to be configured.
The `QuirkProfile` option (`METAL_CORE_QUIRK_PROFILE`) selects a profile that configures metal-core to work around differences between SONiC distributions.
metal-core logs the selected behaviors on startup and refuses to start with an unknown profile.

The behaviors are implemented in [`cmd/internal/switcher/sonic/quirks/behaviors`](cmd/internal/switcher/sonic/quirks/behaviors).

You can select from these profiles:

| Profile | Applicable Platforms | Description |
| --- | --- | --- |
| `community_old` | Community SONiC (< 202411, e.g. 202211–202405) | Baseline SONiC behavior: standard EVPN VXLAN VRF entries (VRF, VLAN, SVI, tunnel map, ARP suppression), `ASIC_DB` port state checks, pre-202411 FRR settings (no `dplane_fpm_sonic`, next-hop groups enabled, unprovisioned interfaces deleted, `match evpn vni` route-maps enabled), and community LLDP `CONFIG_DB` keys (`LLDP\|GLOBAL` / `hello_time`). |
| `community_2025` | Community SONiC (>= 202411, e.g. 2025xx) | Like `community_old`, but configures FRR for `dplane_fpm_sonic` and disables FRR next-hop groups. |
| `community_vpp` | SONiC-VPP (e.g. 202605 with FRR 10.5+) | Like `community_2025`, and keeps unprovisioned interfaces in `frr.conf` instead of deleting them (required by newer FRR versions where `frr-reload` rejects deleting active interfaces). |
| `edgecore2022` | Edgecore SONiC (202211-based, FRR 9.0.1) | Like `community_old`, but omits `match evpn vni` outbound route-maps to work around a bug in FRR < 9.0.4. |
| `edgecore2021` | Edgecore SONiC (2021-based) | Like `community_old`, but uses legacy pre-2021 LLDP `CONFIG_DB` keys (`LLDP\|Global` / `hello_timer`). |
| `broadcom_enterprise_2022` | Broadcom Enterprise SONiC (202211-based) | Same behaviors as `community_old`. Currently untested. |
| `asternos` | Asterfusion AsterNOS (e.g. v6.1, based on Community SONiC 202511) | Uses L3-only VNI VRF entries (no VLAN, SVI, tunnel map, or ARP suppression), `STATE_DB` port state checks, `dplane_fpm_sonic`, disabled FRR next-hop groups, keeps unprovisioned interfaces in `frr.conf`, and uses AsterNOS LLDP `CONFIG_DB` keys (`LLDP\|lldp` / `tx_interval` and per-port `lldp_local_portid`). |

## Port State Checks on SONiC Switches

Before a port changes its role, e.g. from a machine port in a VRF to an unprovisioned port in the PXE VLAN, metal-core removes the old configuration and waits until the switch has actually torn it down.
Where metal-core looks for that state depends on the port state behavior of the selected quirk profile.

- `AsicDb`: checks the SAI bridge port and router interface objects in the `ASIC_DB`, located via the OID maps in the `COUNTERS_DB`. This waits until syncd has removed the objects from the ASIC, but relies on SONiC internals that differ between vendors and releases.
- `StateDb`: checks `VLAN_MEMBER_TABLE` and `INTERFACE_TABLE` in the `STATE_DB`, which are maintained by vlanmgrd and intfmgrd. This only depends on the state tables SONiC uses to coordinate its own daemons, but it confirms that the change was handed to orchagent, not that it reached the ASIC.
