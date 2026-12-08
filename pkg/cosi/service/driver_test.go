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

package service

import (
	"context"
	"net"
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestWithRPCDeadlineBoundsHandler(t *testing.T) {
	interceptor := withRPCDeadline(10 * time.Millisecond)
	_, err := interceptor(
		context.Background(),
		nil,
		&grpc.UnaryServerInfo{FullMethod: "/test/slow"},
		func(ctx context.Context, _ any) (any, error) {
			<-ctx.Done()
			return nil, status.Error(codes.DeadlineExceeded, ctx.Err().Error())
		},
	)
	if status.Code(err) != codes.DeadlineExceeded {
		t.Fatalf("status code = %v, want DeadlineExceeded", status.Code(err))
	}
}

func TestWithRPCDeadlinePreservesCallerDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	start := time.Now()
	_, err := withRPCDeadline(time.Nanosecond)(
		ctx,
		nil,
		&grpc.UnaryServerInfo{FullMethod: "/test/caller-deadline"},
		func(ctx context.Context, _ any) (any, error) {
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) < time.Hour-time.Second {
				return nil, status.Error(codes.Internal, "caller deadline was replaced")
			}
			return nil, nil
		},
	)
	if err != nil {
		t.Fatalf("interceptor returned error: %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("deadline check took unexpectedly long")
	}
}

// TestDriverRunStartsAndStops verifies that the driver binds its Unix socket
// and shuts down cleanly when its context is canceled.
func TestDriverRunStartsAndStops(t *testing.T) {
	endpoint := "unix://" + filepath.Join(t.TempDir(), "cosi.sock")
	driver := NewDriver(zap.NewNop().Sugar(), &ProvisionerServer{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() { errCh <- driver.Run(ctx, endpoint) }()

	deadline := time.After(2 * time.Second)
	for {
		conn, err := net.Dial("unix", filepath.Clean(endpoint[len("unix://"):]))
		if err == nil {
			_ = conn.Close()
			break
		}
		select {
		case <-deadline:
			t.Fatalf("driver did not create its socket: %v", err)
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("driver shutdown failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("driver did not stop after context cancellation")
	}
}

// TestDriverRunRejectsNonUnixEndpoint verifies the driver rejects unsupported
// transport endpoints before starting a server.
func TestDriverRunRejectsNonUnixEndpoint(t *testing.T) {
	driver := NewDriver(zap.NewNop().Sugar(), &ProvisionerServer{})
	if err := driver.Run(context.Background(), "tcp://127.0.0.1:0"); err == nil {
		t.Fatal("non-Unix endpoint was accepted")
	}
}
