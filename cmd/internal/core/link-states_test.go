package core

import (
	"net"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGetLinkStates(t *testing.T) {
	ifs, err := net.Interfaces()
	require.NoError(t, err)

	links, err := getLinkStates()
	require.NoError(t, err)
	require.Len(t, links, len(ifs))

	for _, nic := range ifs {
		_, err := links.isUp(nic.Name)
		require.NoError(t, err)
	}
}

func TestLinkStates_isUp(t *testing.T) {
	links := linkStates{"up": true, "down": false}

	up, err := links.isUp("up")
	require.NoError(t, err)
	require.True(t, up)

	up, err = links.isUp("down")
	require.NoError(t, err)
	require.False(t, up)

	_, err = links.isUp("missing")
	require.Error(t, err)

	// a failed snapshot results in a nil map
	_, err = linkStates(nil).isUp("up")
	require.Error(t, err)
}
