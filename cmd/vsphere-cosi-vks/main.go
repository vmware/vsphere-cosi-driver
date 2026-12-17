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
	"os"
	"os/signal"
	"syscall"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/vks/health"
)

const defaultHealthProbeBindAddress = ":8081"

type options struct {
	healthProbeBindAddress string
}

func main() {
	opts, err := parseOptions(os.Args[1:])
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintf(os.Stderr, "invalid command-line options: %v\n", err)
		os.Exit(2)
	}

	log, err := newLogger()
	if err != nil {
		fmt.Fprintf(os.Stderr, "unable to create logger: %v\n", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	listener, err := net.Listen("tcp", opts.healthProbeBindAddress)
	if err != nil {
		log.Errorw("unable to listen for health probes", "address", opts.healthProbeBindAddress, "error", err)
		os.Exit(1)
	}

	server := health.NewServer()
	// The driver's own setup goes here, before the server reports ready.
	server.SetReady(true)

	log.Infow("starting the VKS COSI driver", "health_probe_address", listener.Addr().String())
	if err := server.Run(ctx, listener); err != nil {
		log.Errorw("exiting on error", "error", err)
		os.Exit(1)
	}
}

func parseOptions(args []string) (options, error) {
	opts := options{healthProbeBindAddress: defaultHealthProbeBindAddress}

	flags := flag.NewFlagSet("vsphere-cosi-vks", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	flags.StringVar(&opts.healthProbeBindAddress, "health-probe-bind-address", opts.healthProbeBindAddress,
		"address the liveness and readiness endpoints listen on")
	if err := flags.Parse(args); err != nil {
		return options{}, err
	}
	if flags.NArg() > 0 {
		return options{}, fmt.Errorf("unexpected command-line arguments: %q", flags.Args())
	}
	if opts.healthProbeBindAddress == "" {
		return options{}, errors.New("--health-probe-bind-address must not be empty")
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
