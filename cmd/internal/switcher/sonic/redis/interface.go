package redis

import (
	"context"
	"fmt"

	"github.com/avast/retry-go/v4"
)

// EnsureNotRouted removes the layer 3 configuration of the interface (VRF membership and addresses)
// and waits until the router interface is gone from the ASIC.
func (a *Applier) EnsureNotRouted(ctx context.Context, interfaceName string) error {
	configured, err := a.db.Config.ExistInterfaceConfiguration(ctx, interfaceName)
	if err != nil {
		return fmt.Errorf("could not retrieve interface configuration for %s: %w", interfaceName, err)
	}

	var routed bool
	oid, known := a.rifOidMap[interfaceName]
	if known {
		routed, err = a.db.Asic.ExistRouterInterface(ctx, oid)
		if err != nil {
			return fmt.Errorf("could not retrieve state data for interface %s: %w", interfaceName, err)
		}
	}

	if !configured && !routed {
		return nil
	}

	if configured && !routed {
		// the router interface may have been created or recreated after the OID maps were refreshed at the start of this apply;
		// without its current OID, we cannot wait for the ASIC to release it before recreating the interface in another VRF
		if err := a.refreshRifOidMap(ctx); err != nil {
			return err
		}
		if oid, known = a.rifOidMap[interfaceName]; known {
			routed, err = a.db.Asic.ExistRouterInterface(ctx, oid)
			if err != nil {
				return fmt.Errorf("could not retrieve state data for interface %s: %w", interfaceName, err)
			}
		}
	}

	a.log.Info("remove routing configuration for interface", "name", interfaceName)
	err = a.db.Config.DeleteInterfaceConfiguration(ctx, interfaceName)
	if err != nil {
		return fmt.Errorf("could not remove configuration for interface %s: %w", interfaceName, err)
	}

	if !routed {
		a.log.Warn("router interface not found in asic, cannot wait for release", "name", interfaceName, "oid", oid)
		return nil
	}

	return retry.Do(
		func() error {
			configured, err := a.db.Asic.ExistRouterInterface(ctx, oid)
			if err != nil {
				return err
			}
			if configured {
				a.log.Debug("interface is still routed", "name", interfaceName)
				return fmt.Errorf("interface %s is still routed", interfaceName)
			}
			return nil
		},
	)
}
