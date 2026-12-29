package switcher

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"

	apiv2 "github.com/metal-stack/api/go/metalstack/api/v2"

	"github.com/metal-stack/metal-core/cmd/internal/switcher/cumulus"
	"github.com/metal-stack/metal-core/cmd/internal/switcher/sonic"
	"github.com/metal-stack/metal-core/cmd/internal/switcher/sonic/quirks"

	"github.com/metal-stack/metal-core/cmd/internal/switcher/types"
)

type NOSType int

const (
	SONiC NOSType = iota
	CUMULUS
)

type NOS interface {
	SanitizeConfig(cfg *types.Conf)
	Apply(ctx context.Context, cfg *types.Conf) error
	IsInitialized(ctx context.Context) (initialized bool, err error)
	GetNics(ctx context.Context, blacklist []string) ([]*apiv2.SwitchNic, error)
	GetOS() (*apiv2.SwitchOS, error)
	GetSwitchPorts(ctx context.Context) ([]*net.Interface, error)
	GetManagement() (ip, user string, err error)
}

func NewNOS(log *slog.Logger, frrTplFile, interfacesTplFile string, interfaceNamingSchema sonic.InterfaceNamingSchema, quirks quirks.SonicQuirks) (NOS, error) {
	switch IdentifyNOS() {
	case SONiC:
		log.Info("create sonic NOS")
		nos, err := sonic.New(log.With("os", "sonic"), frrTplFile, interfaceNamingSchema, quirks)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize SONiC NOS %w", err)
		}
		return nos, nil
	case CUMULUS:
		log.Info("create cumulus NOS")
		return cumulus.New(log.With("os", "cumulus"), frrTplFile, interfacesTplFile), nil
	default:
		log.Error("Unimplemented NOS detected")
		return nil, fmt.Errorf("Unimplemented NOS detected")
	}
}

func IdentifyNOS() NOSType {
	if _, err := os.Stat(sonic.SonicVersionFile); err == nil {
		return SONiC
	}
	return CUMULUS
}
