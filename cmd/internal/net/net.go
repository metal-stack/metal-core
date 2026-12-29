package net

import (
	"fmt"
	"net"

	apiv2 "github.com/metal-stack/api/go/metalstack/api/v2"
)

type LinkStates map[string]apiv2.SwitchPortStatus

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

func (l LinkStates) Get(nicname string) (apiv2.SwitchPortStatus, error) {
	status, ok := l[nicname]
	if !ok {
		return apiv2.SwitchPortStatus_SWITCH_PORT_STATUS_UNKNOWN, fmt.Errorf("no link status for interface %q", nicname)
	}
	return status, nil
}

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
