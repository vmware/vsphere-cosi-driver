/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Command vsphere-cosi-vks is the COSI driver for VKS clusters. It runs in the
// VKS cluster and mirrors BucketClaims and BucketAccesses to the Supervisor.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	cosi "sigs.k8s.io/container-object-storage-interface/proto"
	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/vks"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/vks/config"
)

const (
	defaultHealthProbeBindAddress = ":8081"

	livenessPath  = "/healthz"
	readinessPath = "/readyz"

	readHeaderTimeout = 5 * time.Second
	shutdownTimeout   = 5 * time.Second
)

type options struct {
	healthProbeBindAddress string
	providerCredsDir       string
	configPath             string
}

func main() {
	os.Exit(runCommand(os.Args[1:]))
}

// runCommand is main without the process exit: it returns the exit status.
func runCommand(args []string) int {
	opts, err := parseOptions(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(os.Stderr, "invalid command-line options: %v\n", err)
		return 2
	}

	log, err := newLogger()
	if err != nil {
		fmt.Fprintf(os.Stderr, "unable to create logger: %v\n", err)
		return 1
	}

	endpoint := os.Getenv(cositypes.EnvVarEndpoint)
	if endpoint == "" {
		log.Errorw("COSI endpoint cannot be empty", "environment_variable", cositypes.EnvVarEndpoint)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	healthListener, err := net.Listen("tcp", opts.healthProbeBindAddress)
	if err != nil {
		log.Errorw("unable to listen for health probes", "address", opts.healthProbeBindAddress, "error", err)
		return 1
	}
	cosiListener, err := listenCOSI(endpoint)
	if err != nil {
		log.Errorw("unable to listen for COSI requests", "endpoint", endpoint, "error", err)
		_ = healthListener.Close()
		return 1
	}

	provisioner, err := newProvisioner(opts, log)
	if err != nil {
		log.Errorw("unable to set up the provisioner", "error", err)
		_ = healthListener.Close()
		_ = cosiListener.Close()
		return 1
	}
	return serveDriver(ctx, log, endpoint, healthListener, cosiListener, provisioner)
}

// serveDriver runs the driver on the listeners until ctx is cancelled or one of
// the servers fails, and returns the exit status.
func serveDriver(ctx context.Context, log *zap.SugaredLogger, endpoint string, healthListener, cosiListener net.Listener,
	provisioner cosi.ProvisionerServer) int {
	var health probes
	health.ready.Store(true)

	log.Infow("starting the VKS COSI driver", "name", cositypes.Name, "endpoint", endpoint,
		"health_probe_address", healthListener.Addr().String())
	if err := run(ctx, healthListener, cosiListener, &health, provisioner); err != nil {
		log.Errorw("exiting on error", "error", err)
		return 1
	}
	return 0
}

// newProvisioner builds the Provisioner from the credentials and configuration
// VKS mounts into the pod and from the pod's own service account.
func newProvisioner(opts options, log *zap.SugaredLogger) (*vks.Provisioner, error) {
	cfg, err := config.Load(opts.providerCredsDir, opts.configPath)
	if err != nil {
		return nil, fmt.Errorf("unable to load the Supervisor configuration: %w", err)
	}
	supervisor, err := vks.NewSupervisorClient(cfg)
	if err != nil {
		return nil, err
	}
	guest, err := vks.NewInClusterGuestClient()
	if err != nil {
		return nil, err
	}
	return vks.NewProvisioner(guest, supervisor, cfg.Cluster, log)
}

// run serves the health endpoints and the COSI services until ctx is cancelled
// or either server fails, and stops both before it returns.
func run(ctx context.Context, healthListener, cosiListener net.Listener, health *probes,
	provisioner cosi.ProvisionerServer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	results := make(chan error, 2)
	go func() { results <- serve(ctx, healthListener, health.handler()) }()
	go func() { results <- serveCOSI(ctx, cosiListener, provisioner) }()

	first := <-results
	cancel()
	return errors.Join(first, <-results)
}

// probes answers the liveness and readiness probes. It is not ready until ready
// is set.
type probes struct {
	ready atomic.Bool
}

func (p *probes) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+livenessPath, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, "ok")
	})
	mux.HandleFunc("GET "+readinessPath, func(w http.ResponseWriter, _ *http.Request) {
		if !p.ready.Load() {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprint(w, "ok")
	})
	return mux
}

// serve answers requests on listener until ctx is cancelled, then shuts down
// gracefully. It returns nil after a clean shutdown.
func serve(ctx context.Context, listener net.Listener, handler http.Handler) error {
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
	}

	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener) }()

	select {
	case err := <-serveErr:
		return fmt.Errorf("health server stopped: %w", err)
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("unable to shut down the health server: %w", err)
	}
	if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("health server stopped: %w", err)
	}
	return nil
}

func parseOptions(args []string) (options, error) {
	opts := options{
		healthProbeBindAddress: defaultHealthProbeBindAddress,
		providerCredsDir:       config.DefaultProviderCredsDir,
		configPath:             config.DefaultConfigPath,
	}

	flags := flag.NewFlagSet("vsphere-cosi-vks", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	flags.StringVar(&opts.healthProbeBindAddress, "health-probe-bind-address", opts.healthProbeBindAddress,
		"address the liveness and readiness endpoints listen on")
	flags.StringVar(&opts.providerCredsDir, "provider-credentials-dir", opts.providerCredsDir,
		"directory with the token, ca.crt and namespace files for the Supervisor")
	flags.StringVar(&opts.configPath, "config-path", opts.configPath,
		"path of the file that holds the Supervisor endpoint and the cluster UID")
	if err := flags.Parse(args); err != nil {
		return options{}, err
	}
	if flags.NArg() > 0 {
		return options{}, fmt.Errorf("unexpected command-line arguments: %q", flags.Args())
	}
	if opts.healthProbeBindAddress == "" {
		return options{}, errors.New("--health-probe-bind-address must not be empty")
	}
	if opts.providerCredsDir == "" {
		return options{}, errors.New("--provider-credentials-dir must not be empty")
	}
	if opts.configPath == "" {
		return options{}, errors.New("--config-path must not be empty")
	}
	return opts, nil
}

func newLogger() (*zap.SugaredLogger, error) {
	config := zap.NewProductionConfig()
	config.EncoderConfig.TimeKey = "time"
	config.EncoderConfig.EncodeTime = zapcore.RFC3339NanoTimeEncoder
	logger, err := config.Build()
	if err != nil {
		return nil, err
	}
	return logger.Sugar(), nil
}
