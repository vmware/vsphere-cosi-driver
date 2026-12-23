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
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	cosi "sigs.k8s.io/container-object-storage-interface/proto"
	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
)

const fakeBucketID = "bc-fake-id"

// fakeProvisioner returns a fixed bucket ID from DriverGenerateBucketId. The
// other Provisioner RPCs return codes.Unimplemented.
type fakeProvisioner struct {
	cosi.UnimplementedProvisionerServer
}

func (fakeProvisioner) DriverGenerateBucketId(context.Context, *cosi.DriverGenerateBucketIdRequest) (*cosi.DriverGenerateBucketIdResponse, error) {
	return &cosi.DriverGenerateBucketIdResponse{BucketId: fakeBucketID}, nil
}

// testSocketEndpoint returns a unix endpoint in a short temporary directory,
// because unix socket paths are limited to about 100 characters.
func testSocketEndpoint(t *testing.T) (endpoint, path string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "cosi")
	if err != nil {
		t.Fatalf("unable to create a temporary directory: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path = filepath.Join(dir, "cosi.sock")
	return "unix://" + path, path
}

// dialSocket returns a gRPC client for the unix socket at path.
func dialSocket(t *testing.T, path string) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient("unix://"+path, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("unable to create the gRPC client: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// clusterlessEnv makes rest.InClusterConfig fail, so newProvisioner returns an
// error without reaching for a Kubernetes API server.
func clusterlessEnv(t *testing.T) {
	t.Helper()
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
}

func TestRunCommandExitStatus(t *testing.T) {
	endpoint, _ := testSocketEndpoint(t)

	tests := []struct {
		name     string
		args     []string
		endpoint string
		want     int
	}{
		{name: "help exits zero", args: []string{"--help"}, endpoint: endpoint, want: 0},
		{name: "unknown flag is a usage error", args: []string{"--unknown"}, endpoint: endpoint, want: 2},
		{name: "unexpected argument is a usage error", args: []string{"extra"}, endpoint: endpoint, want: 2},
		{name: "invalid QPS is a usage error", args: []string{"--kubernetes-client-qps=0"}, endpoint: endpoint, want: 2},
		{name: "missing endpoint", endpoint: "", want: 1},
		{name: "outside a cluster the provisioner cannot be built", endpoint: endpoint, want: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clusterlessEnv(t)
			t.Setenv(cositypes.EnvVarEndpoint, tc.endpoint)

			if got := runCommand(tc.args); got != tc.want {
				t.Fatalf("runCommand(%q) = %d, want %d", tc.args, got, tc.want)
			}
		})
	}
}

func TestServeDriver(t *testing.T) {
	t.Run("serves the provisioner until cancelled", func(t *testing.T) {
		endpoint, path := testSocketEndpoint(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		done := make(chan int, 1)
		go func() { done <- serveDriver(ctx, zap.NewNop().Sugar(), fakeProvisioner{}, endpoint) }()

		conn := dialSocket(t, path)
		rpcCtx, rpcCancel := context.WithTimeout(ctx, 10*time.Second)
		defer rpcCancel()

		// WaitForReady holds the first RPC until the driver starts serving.
		response, err := cosi.NewProvisionerClient(conn).DriverGenerateBucketId(rpcCtx,
			&cosi.DriverGenerateBucketIdRequest{}, grpc.WaitForReady(true))
		if err != nil {
			cancel()
			t.Fatalf("DriverGenerateBucketId through serveDriver: %v", err)
		}
		if response.GetBucketId() != fakeBucketID {
			cancel()
			t.Fatalf("bucket ID = %q, want %q: the provisioner was not served", response.GetBucketId(), fakeBucketID)
		}

		info, err := cosi.NewIdentityClient(conn).DriverGetInfo(rpcCtx, &cosi.DriverGetInfoRequest{})
		if err != nil {
			cancel()
			t.Fatalf("DriverGetInfo through serveDriver: %v", err)
		}
		if info.GetName() != cositypes.Name {
			cancel()
			t.Fatalf("driver name = %q, want %q", info.GetName(), cositypes.Name)
		}

		cancel()
		select {
		case status := <-done:
			if status != 0 {
				t.Fatalf("serveDriver = %d after cancellation, want 0", status)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("serveDriver did not return after the context was cancelled")
		}
	})

	t.Run("reports status 1 for an endpoint that is not a unix socket", func(t *testing.T) {
		if got := serveDriver(context.Background(), zap.NewNop().Sugar(), fakeProvisioner{}, "tcp://127.0.0.1:1"); got != 1 {
			t.Fatalf("serveDriver = %d, want 1", got)
		}
	})
}
