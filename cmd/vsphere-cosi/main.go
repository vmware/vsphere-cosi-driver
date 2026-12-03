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
	"fmt"
	"os"
	"os/signal"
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
	log, err := newLogger()
	if err != nil {
		fmt.Fprintf(os.Stderr, "unable to create logger: %v\n", err)
		os.Exit(1)
	}

	endpoint := os.Getenv(cositypes.EnvVarEndpoint)
	if endpoint == "" {
		log.Errorf("COSI endpoint cannot be empty. Please set the env variable %s.", cositypes.EnvVarEndpoint)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	provisioner, err := newProvisioner(ctx, log)
	if err != nil {
		log.Errorf("unable to create the provisioner: %v", err)
		os.Exit(1)
	}

	if err := service.NewDriver(log, provisioner).Run(ctx, endpoint); err != nil {
		log.Errorf("exiting on error: %v", err)
		os.Exit(1)
	}
}

// newProvisioner wires the COSI backend to per-ObjectStore Secrets.
func newProvisioner(ctx context.Context, log *zap.SugaredLogger) (cosi.ProvisionerServer, error) {
	namespace := cositypes.DefaultNamespace

	restConfig, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("unable to load the in-cluster config: %w", err)
	}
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

	log.Infof("resolving svc-cosi-<objectstore-namespace>-<objectstore-name> Secrets in %s", namespace)
	return service.NewProvisionerServer(
		log,
		backend.NewProvider(resolver),
		store.NewSecretCredentialStore(secrets),
		service.WithBucketClaimAuthorizer(service.NewBucketClaimAuthorizer(dynamicClient)),
	), nil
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
