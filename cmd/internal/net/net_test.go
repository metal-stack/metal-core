package net

import (
	"net"
	"testing"

	apiv2 "github.com/metal-stack/api/go/metalstack/api/v2"
	"github.com/stretchr/testify/require"
)

func TestGetLinkStates(t *testing.T) {
	ifs, err := net.Interfaces()
	require.NoError(t, err)

	states, err := GetLinkStates()
	require.NoError(t, err)
	require.Len(t, states, len(ifs))

	for _, nic := range ifs {
		_, err := states.Get(nic.Name)
		require.NoError(t, err)
	}
}

func TestLinkStates_Get(t *testing.T) {
	states := LinkStates{
		"up":   toPortStatus(net.FlagUp | net.FlagRunning),
		"down": toPortStatus(net.FlagUp),
	}

	status, err := states.Get("up")
	require.NoError(t, err)
	require.Equal(t, apiv2.SwitchPortStatus_SWITCH_PORT_STATUS_UP, status)

	status, err = states.Get("down")
	require.NoError(t, err)
	require.Equal(t, apiv2.SwitchPortStatus_SWITCH_PORT_STATUS_DOWN, status)

	status, err = states.Get("missing")
	require.Error(t, err)
	require.Equal(t, apiv2.SwitchPortStatus_SWITCH_PORT_STATUS_UNKNOWN, status)

	// a failed snapshot results in a nil map
	status, err = LinkStates(nil).Get("up")
	require.Error(t, err)
	require.Equal(t, apiv2.SwitchPortStatus_SWITCH_PORT_STATUS_UNKNOWN, status)
}
