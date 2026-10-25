package redis

import (
	"context"
	"fmt"

	"github.com/avast/retry-go/v4"
)

// ensureNotRouted removes the layer 3 configuration of the interface (VRF membership)
// and waits until the router interface is gone according to the port state.
func (a *Applier) ensureNotRouted(ctx context.Context, interfaceName string) error {
	configured, err := a.db.Config.ExistInterfaceConfiguration(ctx, interfaceName)
	if err != nil {
		return fmt.Errorf("could not retrieve interface configuration for %s: %w", interfaceName, err)
	}

	routed, err := a.portState.IsRouted(ctx, interfaceName)
	if err != nil {
		return fmt.Errorf("could not retrieve state data for interface %s: %w", interfaceName, err)
	}

	if !configured && !routed {
		return nil
	}

	if configured && !routed {
		// the router interface may have been created or recreated after the port state was refreshed at the start of this apply;
		// without its current state, we cannot wait for its release before recreating the interface in another VRF
		if err := a.portState.Refresh(ctx); err != nil {
			return err
		}
		routed, err = a.portState.IsRouted(ctx, interfaceName)
		if err != nil {
			return fmt.Errorf("could not retrieve state data for interface %s: %w", interfaceName, err)
		}
	}

	a.log.Info("remove routing configuration for interface", "name", interfaceName)
	err = a.db.Config.DeleteInterfaceConfiguration(ctx, interfaceName)
	if err != nil {
		return fmt.Errorf("could not remove configuration for interface %s: %w", interfaceName, err)
	}

	if !routed {
		a.log.Warn("router interface not found in port state, cannot wait for release", "name", interfaceName)
		return nil
	}

	return retry.Do(
		func() error {
			routed, err := a.portState.IsRouted(ctx, interfaceName)
			if err != nil {
				return err
			}
			if routed {
				a.log.Debug("interface is still routed", "name", interfaceName)
				return fmt.Errorf("interface %s is still routed", interfaceName)
			}
			return nil
		},
	)
}
