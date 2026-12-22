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
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	cosi "sigs.k8s.io/container-object-storage-interface/proto"
	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
)

// socketEndpoint returns a unix endpoint in a short temporary directory, because
// unix socket paths are limited to about 100 characters.
func socketEndpoint(t *testing.T) (endpoint, path string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "cosi")
	if err != nil {
		t.Fatalf("unable to create a temporary directory: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path = filepath.Join(dir, "cosi.sock")
	return "unix://" + path, path
}

func dial(t *testing.T, path string) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient("unix://"+path, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("unable to create the gRPC client: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func TestListenCOSI(t *testing.T) {
	t.Run("rejects an endpoint that is not a unix socket", func(t *testing.T) {
		if listener, err := listenCOSI("tcp://127.0.0.1:1"); err == nil {
			_ = listener.Close()
			t.Fatal("listenCOSI accepted a tcp endpoint")
		}
	})

	t.Run("replaces a stale socket", func(t *testing.T) {
		endpoint, path := socketEndpoint(t)
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatalf("unable to create the stale socket file: %v", err)
		}
		listener, err := listenCOSI(endpoint)
		if err != nil {
			t.Fatalf("listenCOSI over a stale socket: %v", err)
		}
		_ = listener.Close()
	})

	t.Run("reports a stale path it cannot remove", func(t *testing.T) {
		endpoint, path := socketEndpoint(t)
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatalf("unable to create a directory at the endpoint: %v", err)
		}
		if err := os.WriteFile(filepath.Join(path, "occupied"), nil, 0o600); err != nil {
			t.Fatalf("unable to populate the directory: %v", err)
		}
		listener, err := listenCOSI(endpoint)
		if err == nil {
			_ = listener.Close()
			t.Fatal("listenCOSI replaced a non-empty directory")
		}
		if !strings.Contains(err.Error(), "unable to remove stale socket") {
			t.Fatalf("listenCOSI error = %v, want a stale socket removal error", err)
		}
	})

	t.Run("reports a listen failure", func(t *testing.T) {
		_, path := socketEndpoint(t)
		endpoint := "unix://" + filepath.Join(filepath.Dir(path), "missing", "cosi.sock")
		listener, err := listenCOSI(endpoint)
		if err == nil {
			_ = listener.Close()
			t.Fatal("listenCOSI succeeded in a directory that does not exist")
		}
		if !strings.Contains(err.Error(), "unable to listen on") {
			t.Fatalf("listenCOSI error = %v, want a listen error", err)
		}
	})
}

func TestServeCOSI(t *testing.T) {
	endpoint, path := socketEndpoint(t)
	listener, err := listenCOSI(endpoint)
	if err != nil {
		t.Fatalf("unable to listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serveCOSI(ctx, listener) }()

	conn := dial(t, path)
	rpcCtx, rpcCancel := context.WithTimeout(ctx, 10*time.Second)
	defer rpcCancel()

	t.Run("identity reports the driver name and S3", func(t *testing.T) {
		info, err := cosi.NewIdentityClient(conn).DriverGetInfo(rpcCtx, &cosi.DriverGetInfoRequest{})
		if err != nil {
			t.Fatalf("DriverGetInfo: %v", err)
		}
		if info.GetName() != cositypes.Name {
			t.Fatalf("driver name = %q, want %q", info.GetName(), cositypes.Name)
		}
		protocols := info.GetSupportedProtocols()
		if len(protocols) != 1 || protocols[0].GetType() != cosi.ObjectProtocol_S3 {
			t.Fatalf("supported protocols = %v, want only S3", protocols)
		}
	})

	provisioner := cosi.NewProvisionerClient(conn)
	calls := map[string]func() error{
		"DriverGenerateBucketId": func() error {
			_, err := provisioner.DriverGenerateBucketId(rpcCtx, &cosi.DriverGenerateBucketIdRequest{})
			return err
		},
		"DriverCreateBucket": func() error {
			_, err := provisioner.DriverCreateBucket(rpcCtx, &cosi.DriverCreateBucketRequest{})
			return err
		},
		"DriverGetBucket": func() error {
			_, err := provisioner.DriverGetBucket(rpcCtx, &cosi.DriverGetBucketRequest{})
			return err
		},
		"DriverDeleteBucket": func() error {
			_, err := provisioner.DriverDeleteBucket(rpcCtx, &cosi.DriverDeleteBucketRequest{})
			return err
		},
		"DriverGenerateBucketAccessId": func() error {
			_, err := provisioner.DriverGenerateBucketAccessId(rpcCtx, &cosi.DriverGenerateBucketAccessIdRequest{})
			return err
		},
		"DriverGrantBucketAccess": func() error {
			_, err := provisioner.DriverGrantBucketAccess(rpcCtx, &cosi.DriverGrantBucketAccessRequest{})
			return err
		},
		"DriverRevokeBucketAccess": func() error {
			_, err := provisioner.DriverRevokeBucketAccess(rpcCtx, &cosi.DriverRevokeBucketAccessRequest{})
			return err
		},
	}
	for name, call := range calls {
		t.Run(name+" is not implemented", func(t *testing.T) {
			if got := status.Code(call()); got != codes.Unimplemented {
				t.Fatalf("%s code = %v, want %v", name, got, codes.Unimplemented)
			}
		})
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serveCOSI returned %v after cancellation, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serveCOSI did not return after the context was cancelled")
	}
}

func TestRun(t *testing.T) {
	newListeners := func(t *testing.T) (net.Listener, net.Listener, string) {
		t.Helper()
		healthListener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("unable to listen for health probes: %v", err)
		}
		endpoint, path := socketEndpoint(t)
		cosiListener, err := listenCOSI(endpoint)
		if err != nil {
			t.Fatalf("unable to listen for COSI requests: %v", err)
		}
		return healthListener, cosiListener, path
	}

	t.Run("serves both until cancelled", func(t *testing.T) {
		healthListener, cosiListener, path := newListeners(t)
		var health probes
		health.ready.Store(true)

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- run(ctx, healthListener, cosiListener, &health) }()

		response, err := http.Get("http://" + healthListener.Addr().String() + readinessPath)
		if err != nil {
			cancel()
			t.Fatalf("unable to reach the health endpoint: %v", err)
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusOK {
			cancel()
			t.Fatalf("readiness = %d, want %d", response.StatusCode, http.StatusOK)
		}
		rpcCtx, rpcCancel := context.WithTimeout(ctx, 10*time.Second)
		defer rpcCancel()
		if _, err := cosi.NewIdentityClient(dial(t, path)).DriverGetInfo(rpcCtx, &cosi.DriverGetInfoRequest{}); err != nil {
			cancel()
			t.Fatalf("DriverGetInfo through run: %v", err)
		}

		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("run returned %v after cancellation, want nil", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("run did not return after the context was cancelled")
		}
	})

	t.Run("stops both when the COSI server fails", func(t *testing.T) {
		healthListener, cosiListener, _ := newListeners(t)
		_ = cosiListener.Close()
		var health probes

		done := make(chan error, 1)
		go func() { done <- run(context.Background(), healthListener, cosiListener, &health) }()

		select {
		case err := <-done:
			if err == nil {
				t.Fatal("run returned nil although the COSI server failed")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("run did not return after the COSI server failed")
		}
	})
}
