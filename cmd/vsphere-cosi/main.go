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

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	cosi "sigs.k8s.io/container-object-storage-interface/proto"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/backend"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/service"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/store"
	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
)

func main() {
	os.Exit(runCommand(os.Args[1:]))
}

// runCommand is main without the process exit: it returns the exit status.
func runCommand(args []string) int {
	options, err := parseDriverOptions(args)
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

	provisioner, err := newProvisioner(ctx, log, options, rest.InClusterConfig)
	if err != nil {
		log.Errorw("unable to create the provisioner", "error", err)
		return 1
	}
	return serveDriver(ctx, log, provisioner, endpoint)
}

// serveDriver serves the COSI driver on endpoint until ctx is cancelled and
// returns the exit status.
func serveDriver(ctx context.Context, log *zap.SugaredLogger, provisioner cosi.ProvisionerServer, endpoint string) int {
	if err := service.NewDriver(log, provisioner).Run(ctx, endpoint); err != nil {
		log.Errorw("exiting on error", "error", err)
		return 1
	}
	return 0
}

// newProvisioner wires the COSI backend to per-ObjectStore Secrets. loadConfig supplies the
// Kubernetes configuration: the driver passes rest.InClusterConfig, and tests pass a fake.
func newProvisioner(ctx context.Context, log *zap.SugaredLogger, options driverOptions,
	loadConfig func() (*rest.Config, error)) (cosi.ProvisionerServer, error) {
	restConfig, err := loadConfig()
	if err != nil {
		return nil, fmt.Errorf("unable to load the in-cluster config: %w", err)
	}
	return newProvisionerForConfig(ctx, log, options, restConfig)
}

// newProvisionerForConfig is newProvisioner with the Kubernetes configuration supplied
// by the caller, so tests can point it at a fake API server.
func newProvisionerForConfig(ctx context.Context, log *zap.SugaredLogger, options driverOptions,
	restConfig *rest.Config) (cosi.ProvisionerServer, error) {
	// Supervisor Services run in an AppPlatform-generated svc-cosi-* namespace.
	// Use the Downward API namespace so the Secret informer and credential store
	// stay within the namespace whose Role grants list/watch access. Keep the
	// legacy default for local manifests that do not set POD_NAMESPACE.
	namespace := os.Getenv("POD_NAMESPACE")
	if namespace == "" {
		namespace = cositypes.DefaultNamespace
	}

	configureKubernetesClient(restConfig, options)
	client, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("unable to create the Kubernetes client: %w", err)
	}
	dynamicClient, err := dynamic.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("unable to create the dynamic Kubernetes client: %w", err)
	}
	secrets := client.CoreV1().Secrets(namespace)
	store.NewServiceSecretWatcher(client, namespace, log).Start(ctx)
	resolver := store.NewServiceSecretResolver(secrets)

	log.Infow("resolving service Secrets", "namespace", namespace,
		"secret_name_pattern", "svc-cosi-<objectstore-namespace>-<objectstore-name>-<hash>")
	return service.NewProvisionerServer(
		log,
		backend.NewProvider(resolver, log),
		store.NewSecretCredentialStore(secrets),
		service.WithBucketClaimAuthorizer(service.NewBucketClaimAuthorizer(dynamicClient)),
	), nil
}

const (
	kubernetesClientQPS   = 50
	kubernetesClientBurst = 100
)

type driverOptions struct {
	kubernetesClientQPS   float64
	kubernetesClientBurst int
}

func parseDriverOptions(args []string) (driverOptions, error) {
	options := driverOptions{
		kubernetesClientQPS:   kubernetesClientQPS,
		kubernetesClientBurst: kubernetesClientBurst,
	}

	flags := flag.NewFlagSet("vsphere-cosi", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	flags.Float64Var(&options.kubernetesClientQPS, "kubernetes-client-qps", options.kubernetesClientQPS,
		"maximum sustained Kubernetes API requests per second")
	flags.IntVar(&options.kubernetesClientBurst, "kubernetes-client-burst", options.kubernetesClientBurst,
		"maximum burst of Kubernetes API requests")
	if err := flags.Parse(args); err != nil {
		return driverOptions{}, err
	}
	if flags.NArg() > 0 {
		return driverOptions{}, fmt.Errorf("unexpected command-line arguments: %q", flags.Args())
	}
	qps := float32(options.kubernetesClientQPS)
	if qps <= 0 || math.IsNaN(float64(qps)) || math.IsInf(float64(qps), 0) ||
		options.kubernetesClientQPS > math.MaxFloat32 {
		return driverOptions{}, fmt.Errorf("--kubernetes-client-qps must be greater than 0 and no larger than %g", math.MaxFloat32)
	}
	if options.kubernetesClientBurst <= 0 {
		return driverOptions{}, fmt.Errorf("--kubernetes-client-burst must be greater than 0")
	}
	return options, nil
}

func configureKubernetesClient(config *rest.Config, options driverOptions) {
	config.QPS = float32(options.kubernetesClientQPS)
	config.Burst = options.kubernetesClientBurst
}

func newLogger() (*zap.SugaredLogger, error) {
	config := zap.NewProductionConfig()
	config.EncoderConfig.TimeKey = "time"
	config.EncoderConfig.EncodeTime = zapcore.RFC3339NanoTimeEncoder
	switch strings.ToLower(os.Getenv("VSPHERE_COSI_LOG_LEVEL")) {
	case "", "info":
	case "debug":
		config.Level = zap.NewAtomicLevelAt(zap.DebugLevel)
	default:
		return nil, fmt.Errorf("VSPHERE_COSI_LOG_LEVEL must be info or debug")
	}
	logger, err := config.Build()
	if err != nil {
		return nil, err
	}
	return logger.Sugar(), nil
}
