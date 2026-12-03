//go:build client

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	httppprof "net/http/pprof"
	"net/netip"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kelseyhightower/envconfig"
	clientv2 "github.com/metal-stack/api/go/client"
	apiv2 "github.com/metal-stack/api/go/metalstack/api/v2"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/metal-stack/metal-core/cmd/internal/core"
	"github.com/metal-stack/metal-core/cmd/internal/metrics"
	"github.com/metal-stack/metal-core/cmd/internal/switcher"
	"github.com/metal-stack/metal-core/cmd/internal/switcher/sonic"
	"github.com/metal-stack/metal-core/cmd/internal/switcher/sonic/quirks"
	"github.com/metal-stack/metal-core/cmd/internal/switcher/types"
	"github.com/metal-stack/v"
	"go.yaml.in/yaml/v4"
)

const phonedHomeInterval = time.Minute

func Run() {
	cfg := &Config{}
	if err := envconfig.Process("METAL_CORE", cfg); err != nil {
		panic(fmt.Errorf("bad configuration:%w", err))
	}

	lvl := slog.LevelInfo
	switch strings.ToLower(cfg.LogLevel) {
	case "info":
		lvl = slog.LevelInfo
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: lvl, AddSource: true}))

	log.Info("metal-core version", "version", v.V)
	log.Info("configuration", "cfg", cfg)

	var sonicQuirks quirks.SonicQuirks

	if switcher.IdentifyNOS() == switcher.SONiC {
		quirkProfile, ok := quirks.QuirkProfiles[cfg.QuirkProfile]

		if !ok {
			log.Error("invalid quirk profile specified", "profile", cfg.QuirkProfile, "valid", slices.Sorted(maps.Keys(quirks.QuirkProfiles)))
			os.Exit(1)
		}
		sonicQuirks = quirkProfile()
		log.Info("using quirk profile", "profile", cfg.QuirkProfile, "quirks", sonicQuirks)
	}

	for _, route := range cfg.AdditionalMgmtRoutes {
		if _, err := netip.ParsePrefix(route); err != nil {
			log.Error("invalid cidr in additional mgmt routes", "cidr", route, "error", err)
			os.Exit(1)
		}
	}

	client, err := newApiClient(log, cfg.ApiURL, cfg.ApiserverTokenFile)
	if err != nil {
		log.Error("failed to create metal-apiserver client", "error", err)
		os.Exit(1)
	}

	client.Ping(context.Background(), &clientv2.PingConfig{
		ComponentType: apiv2.ComponentType_COMPONENT_TYPE_METAL_CORE,
		Version: apiv2.Version{
			Version:   v.Version,
			Revision:  v.Revision,
			GitSha1:   v.GitSHA1,
			BuildDate: v.BuildDate,
		},
	})

	nos, err := switcher.NewNOS(log, cfg.FrrTplFile, cfg.InterfacesTplFile, sonic.InterfaceNamingSchema(cfg.InterfaceNamingSchema), sonicQuirks)
	if err != nil {
		log.Error("failed to create NOS instance", "error", err)
		os.Exit(1)
	}

	metrics := metrics.New()
	vrfs, err := getStaticVRFs(cfg.StaticVRFsFile)
	if err != nil {
		log.Error("failed to assemble static vrfs", "error", err)
		os.Exit(1)
	}

	c := core.New(core.Config{
		Log:                   log,
		LogLevel:              cfg.LogLevel,
		CIDR:                  cfg.CIDR,
		LoopbackIP:            cfg.LoopbackIP,
		ASN:                   cfg.ASN,
		PartitionID:           cfg.PartitionID,
		RackID:                cfg.RackID,
		RoomID:                cfg.RoomID,
		ReconfigureSwitch:     cfg.ReconfigureSwitch,
		ManagementGateway:     cfg.ManagementGateway,
		AdditionalMgmtRoutes:  cfg.AdditionalMgmtRoutes,
		AdditionalBridgePorts: cfg.AdditionalBridgePorts,
		AdditionalBridgeVIDs:  cfg.AdditionalBridgeVIDs,
		SpineUplinks:          cfg.SpineUplinks,
		SetSrcLoopback:        cfg.SetSrcLoopback,
		NOS:                   nos,
		Client:                client,
		Metrics:               metrics,
		PXEVlanID:             cfg.PXEVlanID,
		BGPNeighborStateFile:  cfg.BGPNeighborStateFile,
		StaticVRFs:            vrfs,
	})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	err = c.RegisterSwitch(ctx, cfg.Timeout)
	if err != nil {
		log.Error("failed to register switch", "error", err)
		os.Exit(1)
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		c.ConstantlyReconfigureSwitch(ctx, cfg.ReconfigureSwitchInterval, cfg.Timeout)
	})
	wg.Go(func() {
		c.ConstantlyPhoneHome(ctx, phonedHomeInterval)
	})

	metricsAddr := fmt.Sprintf("%v:%d", cfg.MetricsServerBindAddress, cfg.MetricsServerPort)

	log.Info("starting metrics endpoint", "addr", metricsAddr)
	metricsServer := http.NewServeMux()
	metricsServer.Handle("/metrics", promhttp.Handler())
	// see: https://dev.to/davidsbond/golang-debugging-memory-leaks-using-pprof-5di8
	// inspect via
	// go tool pprof -http :8080 localhost:2112/pprof/heap
	// go tool pprof -http :8080 localhost:2112/pprof/goroutine
	metricsServer.Handle("/pprof/heap", httppprof.Handler("heap"))
	metricsServer.Handle("/pprof/goroutine", httppprof.Handler("goroutine"))
	metrics.Init()

	srv := &http.Server{
		Addr:              metricsAddr,
		Handler:           metricsServer,
		ReadHeaderTimeout: 3 * time.Second,
	}

	wg.Go(func() {
		if err = srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			log.Error("unable to start metrics listener", "error", err)
			os.Exit(1)
		}
	})

	<-ctx.Done()

	wg.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err = srv.Shutdown(ctx); err != nil {
			log.Error("unable to shutdown metrics listener", "error", err)
		}
	})

	wg.Wait()
}

func getStaticVRFs(filePath string) (types.Vrfs, error) {
	vrfs := types.Vrfs{}
	if filePath == "" {
		if _, err := os.Stat("/static_vrfs.yaml"); err == nil {
			filePath = "/static_vrfs.yaml"
		} else {
			return vrfs, nil
		}
	}

	fileBytes, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("failed to read static VRFs file: %w", err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(fileBytes))
	dec.KnownFields(true)
	err = dec.Decode(vrfs)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal static VRFs file: %w", err)
	}

	for name, vrf := range vrfs {
		if vrf.VNI == 0 {
			vni, err := strconv.Atoi(strings.TrimPrefix(name, "vrf"))
			if err != nil {
				return nil, fmt.Errorf("failed to apply static vrfs: %w", err)
			}
			vrf.VNI = uint32(vni)
		}
	}

	return vrfs, nil
}

func newApiClient(logger *slog.Logger, apiURL, tokenfilePath string) (clientv2.Client, error) {
	token, err := os.ReadFile(tokenfilePath)
	if err != nil {
		return nil, fmt.Errorf("failed to read token file %s: %w", tokenfilePath, err)
	}
	tokenPersister, err := clientv2.NewFilesystemTokenPersister(tokenfilePath)
	if err != nil {
		return nil, fmt.Errorf("failed to create filesystem token persister: %w", err)
	}

	dialConfig := &clientv2.DialConfig{
		BaseURL:   apiURL,
		Token:     string(token),
		UserAgent: "metal-core",
		Log:       logger.WithGroup("client"),
		TokenRenewal: &clientv2.TokenRenewal{
			PersistTokenFn: tokenPersister,
		},
	}

	return clientv2.New(dialConfig)
}
