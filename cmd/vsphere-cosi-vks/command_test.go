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
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/zap"

	cosi "sigs.k8s.io/container-object-storage-interface/proto"
	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
)

func TestRunCommandExitStatus(t *testing.T) {
	endpoint, _ := socketEndpoint(t)

	// Holding this port makes the health listener fail with EADDRINUSE.
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("unable to listen: %v", err)
	}
	t.Cleanup(func() { _ = occupied.Close() })

	missing := t.TempDir()

	tests := []struct {
		name     string
		args     []string
		endpoint string
		want     int
	}{
		{name: "help exits zero", args: []string{"--help"}, endpoint: endpoint, want: 0},
		{name: "unknown flag is a usage error", args: []string{"--unknown"}, endpoint: endpoint, want: 2},
		{name: "unexpected argument is a usage error", args: []string{"extra"}, endpoint: endpoint, want: 2},
		{name: "empty health address is a usage error", args: []string{"--health-probe-bind-address="}, endpoint: endpoint, want: 2},
		{name: "missing endpoint", args: []string{"--health-probe-bind-address=127.0.0.1:0"}, endpoint: "", want: 1},
		{name: "health address in use", args: []string{"--health-probe-bind-address=" + occupied.Addr().String()}, endpoint: endpoint, want: 1},
		{name: "COSI endpoint is not a unix socket", args: []string{"--health-probe-bind-address=127.0.0.1:0"}, endpoint: "tcp://127.0.0.1:1", want: 1},
		{name: "Supervisor configuration is missing", args: []string{
			"--health-probe-bind-address=127.0.0.1:0",
			"--provider-credentials-dir=" + missing,
			"--config-path=" + filepath.Join(missing, "pvcosi.conf"),
		}, endpoint: endpoint, want: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(cositypes.EnvVarEndpoint, tc.endpoint)

			if got := runCommand(tc.args); got != tc.want {
				t.Fatalf("runCommand(%q) = %d, want %d", tc.args, got, tc.want)
			}
		})
	}
}

func TestServeDriver(t *testing.T) {
	t.Run("serves health and COSI until cancelled", func(t *testing.T) {
		healthListener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("unable to listen for health probes: %v", err)
		}
		endpoint, path := socketEndpoint(t)
		cosiListener, err := listenCOSI(endpoint)
		if err != nil {
			t.Fatalf("unable to listen for COSI requests: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan int, 1)
		go func() {
			done <- serveDriver(ctx, zap.NewNop().Sugar(), endpoint, healthListener, cosiListener, stubProvisioner{})
		}()

		client := &http.Client{Timeout: 10 * time.Second}
		response, err := client.Get("http://" + healthListener.Addr().String() + readinessPath)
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
		info, err := cosi.NewIdentityClient(dial(t, path)).DriverGetInfo(rpcCtx, &cosi.DriverGetInfoRequest{})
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

	t.Run("reports status 1 when the COSI server fails", func(t *testing.T) {
		healthListener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("unable to listen for health probes: %v", err)
		}
		endpoint, _ := socketEndpoint(t)
		cosiListener, err := listenCOSI(endpoint)
		if err != nil {
			t.Fatalf("unable to listen for COSI requests: %v", err)
		}
		_ = cosiListener.Close()

		done := make(chan int, 1)
		go func() {
			done <- serveDriver(context.Background(), zap.NewNop().Sugar(), endpoint, healthListener, cosiListener, stubProvisioner{})
		}()
		select {
		case status := <-done:
			if status != 1 {
				t.Fatalf("serveDriver = %d, want 1", status)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("serveDriver did not return after the COSI server failed")
		}
	})
}
