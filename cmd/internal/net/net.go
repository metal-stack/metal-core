package net

import (
	"fmt"
	"net"

	apiv2 "github.com/metal-stack/api/go/metalstack/api/v2"
)

// LinkStates is a snapshot of the link status of all network interfaces by interface name.
type LinkStates map[string]apiv2.SwitchPortStatus

// GetLinkStates reads the link status of all network interfaces at once.
//
// Use this instead of GetLinkStatus for querying multiple interfaces, because the standard library
// dumps all interfaces from the kernel for every single lookup by name.
func GetLinkStates() (LinkStates, error) {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("cannot query interfaces: %w", err)
	}

	states := make(LinkStates, len(ifs))
	for _, nic := range ifs {
		states[nic.Name] = toPortStatus(nic.Flags)
	}
	return states, nil
}

// Get returns the link status of the given interface. If the interface is not part of the snapshot,
// the status is unknown and an error is returned.
func (l LinkStates) Get(nicname string) (apiv2.SwitchPortStatus, error) {
	status, ok := l[nicname]
	if !ok {
		return apiv2.SwitchPortStatus_SWITCH_PORT_STATUS_UNKNOWN, fmt.Errorf("no link status for interface %q", nicname)
	}
	return status, nil
}

// GetLinkStatus reads the link status of a single network interface.
func GetLinkStatus(nicname string) (apiv2.SwitchPortStatus, error) {
	nic, err := net.InterfaceByName(nicname)
	if err != nil {
		return apiv2.SwitchPortStatus_SWITCH_PORT_STATUS_UNKNOWN, fmt.Errorf("cannot query interface %q : %w", nicname, err)
	}
	return toPortStatus(nic.Flags), nil
}

func toPortStatus(flags net.Flags) apiv2.SwitchPortStatus {
	if flags&net.FlagRunning != 0 {
		return apiv2.SwitchPortStatus_SWITCH_PORT_STATUS_UP
	}
	return apiv2.SwitchPortStatus_SWITCH_PORT_STATUS_DOWN
}
