package sonic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	godbus "github.com/godbus/dbus/v5"
	"github.com/google/go-cmp/cmp"
	"github.com/vishvananda/netlink"

	"github.com/metal-stack/metal-core/cmd/internal/dbus"
	"github.com/metal-stack/metal-core/cmd/internal/switcher/types"
	"github.com/metal-stack/metal-core/cmd/internal/vlan"
)

const (
	// frrVrfVniService writes the output of "show vrf vni json" to frrVrfVniFile.
	frrVrfVniService = "frr-vrf-vni.service"
	frrVrfVniFile    = "/var/run/bgp-neighbors/vrf-vni.json"

	vrfPollInterval = 500 * time.Millisecond
	// The timeouts have to leave enough time for the reload of FRR within the timeout of a reconfiguration.
	kernelTimeout = 5 * time.Second
	frrTimeout    = 3 * time.Second
	// maxReloads limits the additional reloads for the same config.
	maxReloads = 3
)

var errFrrVrfVniServiceMissing = errors.New("service " + frrVrfVniService + " is not installed")

type (
	// kernelVrfs are the VRFs and VXLAN mappings that exist in the kernel.
	kernelVrfs struct {
		// vlanInterfaces maps the VLAN interfaces to their VRF. The VRF is empty if the interface is not part of one.
		vlanInterfaces map[string]string
		// vnis maps the VLANs to the VNI of their VXLAN interface.
		vnis vlan.Mapping
	}

	// frrVrf is a VRF with a VNI as known to FRR.
	frrVrf struct {
		Vrf           string `json:"vrf"`
		VNI           uint32 `json:"vni"`
		VlanInterface string `json:"sviIntf"`
		State         string `json:"state"`
	}

	// vrfChecker makes sure that the VRFs SONiC was configured with have arrived in the kernel and in FRR.
	vrfChecker struct {
		log           *slog.Logger
		readKernel    func() (*kernelVrfs, error)
		readFrr       func(ctx context.Context) ([]frrVrf, error)
		reload        func(ctx context.Context) error
		interval      time.Duration
		kernelTimeout time.Duration
		frrTimeout    time.Duration

		previousCfg *types.Conf
		// waited is set if there was already enough time for the VRFs of the current config to arrive in the kernel.
		waited bool
		// verified is set if FRR knows all VRFs of the current config.
		verified bool
		// reloads counts the additional reloads for the current config.
		reloads int
	}
)

func newVrfChecker(log *slog.Logger) *vrfChecker {
	return &vrfChecker{
		log:        log,
		readKernel: readKernelVrfs,
		readFrr:    readFrrVrfs,
		reload: func(ctx context.Context) error {
			return dbus.Start(ctx, frrReloadService)
		},
		interval:      vrfPollInterval,
		kernelTimeout: kernelTimeout,
		frrTimeout:    frrTimeout,
	}
}

// waitForKernel waits until SONiC has created the VRFs, their VLAN interfaces and VXLAN mappings.
// It has to be called before FRR is reloaded. FRR should be reloaded even if it returns an error, otherwise a single VRF would block all others.
func (v *vrfChecker) waitForKernel(ctx context.Context, cfg *types.Conf) error {
	if v.previousCfg == nil || !cmp.Equal(v.previousCfg, cfg) {
		v.previousCfg = cfg
		v.waited = false
		v.verified = false
		v.reloads = 0
	}

	// waiting again for the same config would only slow down every reconfiguration
	timeout := v.kernelTimeout
	if v.waited {
		timeout = 0
	}
	v.waited = true

	err := v.poll(ctx, timeout, func() error {
		kernel, err := v.readKernel()
		if err != nil {
			return err
		}
		return kernel.check(cfg.Ports.Vrfs)
	})
	if err != nil {
		return fmt.Errorf("vrfs are not completely configured by sonic: %w", err)
	}
	return nil
}

// verifyFrr checks that FRR knows all VRFs with their VNI and VLAN interface. It has to be called after FRR was reloaded.
//
// A reload can succeed even though a VRF is missing afterwards. As the config file does not change anymore, FRR has to be reloaded once more in this case.
func (v *vrfChecker) verifyFrr(ctx context.Context, cfg *types.Conf) error {
	if v.verified {
		return nil
	}

	var missing bool
	check := func() error {
		vrfs, err := v.readFrr(ctx)
		if err != nil {
			missing = false
			return err
		}
		missing, err = v.checkFrr(cfg.Ports.Vrfs, vrfs)
		return err
	}

	err := v.poll(ctx, v.frrTimeout, check)
	if missing && v.reloads < maxReloads {
		v.reloads++
		v.log.Warn("reload frr again because of missing vrfs", "error", err, "attempt", v.reloads)
		if reloadErr := v.reload(ctx); reloadErr != nil {
			return errors.Join(err, fmt.Errorf("reloading frr again failed: %w", reloadErr))
		}
		err = v.poll(ctx, v.frrTimeout, check)
	}

	if errors.Is(err, errFrrVrfVniServiceMissing) {
		v.log.Warn("cannot check if frr knows all vrfs", "error", err)
		v.verified = true
		return nil
	}
	if err != nil {
		return fmt.Errorf("vrfs are not completely known to frr: %w", err)
	}

	v.verified = true
	return nil
}

// poll calls check until it succeeds, but at least once. It returns the last error after the timeout.
func (v *vrfChecker) poll(ctx context.Context, timeout time.Duration, check func() error) error {
	deadline := time.Now().Add(timeout)
	for {
		err := check()
		if err == nil || errors.Is(err, errFrrVrfVniServiceMissing) || !time.Now().Add(v.interval).Before(deadline) {
			return err
		}

		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(v.interval):
		}
	}
}

func (k *kernelVrfs) check(vrfs types.Vrfs) error {
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(vrfs)) {
		vrf := vrfs[name]
		vlanInterface := vlanInterfaceName(vrf)

		if master, ok := k.vlanInterfaces[vlanInterface]; !ok {
			errs = append(errs, fmt.Errorf("vlan interface %s of vrf %s does not exist", vlanInterface, name))
		} else if master != name {
			errs = append(errs, fmt.Errorf("vlan interface %s is in vrf %q instead of %s", vlanInterface, master, name))
		}

		if vni, ok := k.vnis[vrf.VLANID]; !ok || vni != vrf.VNI {
			errs = append(errs, fmt.Errorf("vxlan mapping of vlan %d to vni %d of vrf %s does not exist", vrf.VLANID, vrf.VNI, name))
		}
	}
	return errors.Join(errs...)
}

// checkFrr additionally returns if a VRF or its VNI is missing, which can be fixed with another reload.
func (v *vrfChecker) checkFrr(want types.Vrfs, actual []frrVrf) (missing bool, err error) {
	known := make(map[string]frrVrf, len(actual))
	for _, a := range actual {
		known[a.Vrf] = a
	}

	var errs []error
	for _, name := range slices.Sorted(maps.Keys(want)) {
		vrf := want[name]
		a, ok := known[name]
		switch {
		case !ok || a.VNI != vrf.VNI:
			missing = true
			errs = append(errs, fmt.Errorf("vrf %s with vni %d is missing", name, vrf.VNI))
		case a.VlanInterface != vlanInterfaceName(vrf):
			errs = append(errs, fmt.Errorf("vni %d of vrf %s is attached to vlan interface %s instead of %s", vrf.VNI, name, a.VlanInterface, vlanInterfaceName(vrf)))
		case !strings.EqualFold(a.State, "up"):
			v.log.Warn("vni is not up in frr", "vrf", name, "vni", vrf.VNI, "state", a.State)
		}
	}
	return missing, errors.Join(errs...)
}

func vlanInterfaceName(vrf *types.Vrf) string {
	return fmt.Sprintf("Vlan%d", vrf.VLANID)
}

func readKernelVrfs() (*kernelVrfs, error) {
	links, err := netlink.LinkList()
	if err != nil {
		return nil, fmt.Errorf("unable to list interfaces: %w", err)
	}

	vnis, err := vlan.ReadMapping()
	if err != nil {
		return nil, err
	}

	return &kernelVrfs{vlanInterfaces: vlanInterfacesByVrf(links), vnis: vnis}, nil
}

func vlanInterfacesByVrf(links []netlink.Link) map[string]string {
	vrfs := map[int]string{}
	for _, link := range links {
		if link.Type() == "vrf" {
			vrfs[link.Attrs().Index] = link.Attrs().Name
		}
	}

	vlanInterfaces := map[string]string{}
	for _, link := range links {
		if link.Type() == "vlan" {
			vlanInterfaces[link.Attrs().Name] = vrfs[link.Attrs().MasterIndex]
		}
	}
	return vlanInterfaces
}

func readFrrVrfs(ctx context.Context) ([]frrVrf, error) {
	if err := dbus.Start(ctx, frrVrfVniService); err != nil {
		if isNoSuchUnit(err) {
			return nil, errFrrVrfVniServiceMissing
		}
		return nil, err
	}

	data, err := os.ReadFile(frrVrfVniFile)
	if err != nil {
		return nil, fmt.Errorf("unable to read vrfs of frr: %w", err)
	}
	return parseFrrVrfs(data)
}

func parseFrrVrfs(data []byte) ([]frrVrf, error) {
	var res struct {
		Vrfs []frrVrf `json:"vrfs"`
	}
	if err := json.Unmarshal(data, &res); err != nil {
		return nil, fmt.Errorf("unable to parse vrfs of frr: %w", err)
	}
	return res.Vrfs, nil
}

func isNoSuchUnit(err error) bool {
	var dbusErr godbus.Error
	return errors.As(err, &dbusErr) && dbusErr.Name == "org.freedesktop.systemd1.NoSuchUnit"
}
