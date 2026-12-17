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
	"net"
	"os"
	"strings"

	"google.golang.org/grpc"

	cosi "sigs.k8s.io/container-object-storage-interface/proto"
	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
)

// identityServer reports the driver's name and the protocols it serves.
type identityServer struct {
	cosi.UnimplementedIdentityServer
}

func (identityServer) DriverGetInfo(context.Context, *cosi.DriverGetInfoRequest) (*cosi.DriverGetInfoResponse, error) {
	return &cosi.DriverGetInfoResponse{
		Name: cositypes.Name,
		SupportedProtocols: []*cosi.ObjectProtocol{
			{Type: cosi.ObjectProtocol_S3},
		},
	}, nil
}

// provisionerServer answers every Provisioner RPC with codes.Unimplemented,
// through the embedded server, until the driver mirrors claims to the
// Supervisor.
type provisionerServer struct {
	cosi.UnimplementedProvisionerServer
}

// listenCOSI opens the unix socket the COSI sidecar connects to.
func listenCOSI(endpoint string) (net.Listener, error) {
	path, ok := strings.CutPrefix(endpoint, "unix://")
	if !ok {
		return nil, fmt.Errorf("COSI endpoint must be a unix socket with prefix 'unix://': %s", endpoint)
	}

	// A socket left by a crashed run makes Listen fail with EADDRINUSE.
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("unable to remove stale socket %s: %w", path, err)
	}

	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("unable to listen on %s: %w", endpoint, err)
	}
	return listener, nil
}

// serveCOSI serves the Identity and Provisioner services on listener until ctx
// is cancelled, then stops gracefully. It returns nil after a clean shutdown.
func serveCOSI(ctx context.Context, listener net.Listener) error {
	server := grpc.NewServer()
	cosi.RegisterIdentityServer(server, identityServer{})
	cosi.RegisterProvisionerServer(server, provisionerServer{})

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		server.GracefulStop()
	}()

	if err := server.Serve(listener); err != nil {
		return fmt.Errorf("COSI gRPC server failed: %w", err)
	}
	<-stopped
	return nil
}
