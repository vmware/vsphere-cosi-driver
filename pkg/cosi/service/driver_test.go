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
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/emptypb"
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
}

func TestGracefulStopForcesStopAfterTimeout(t *testing.T) {
	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer()
	started := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	server.RegisterService(&grpc.ServiceDesc{
		ServiceName: "test.Blocking",
		Methods: []grpc.MethodDesc{{
			MethodName: "Call",
			Handler: func(_ any, ctx context.Context, decode func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
				request := new(emptypb.Empty)
				if err := decode(request); err != nil {
					return nil, err
				}
				close(started)
				select {
				case <-ctx.Done():
					return nil, status.Error(codes.Canceled, ctx.Err().Error())
				case <-release:
					return &emptypb.Empty{}, nil
				}
			},
		}},
	}, nil)
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener) }()

	conn, err := grpc.DialContext(context.Background(), "bufconn",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	callErr := make(chan error, 1)
	go func() {
		callErr <- conn.Invoke(context.Background(), "/test.Blocking/Call", &emptypb.Empty{}, &emptypb.Empty{})
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("blocking RPC did not start")
	}

	stopped := make(chan struct{})
	go func() {
		gracefulStop(server, 100*time.Millisecond)
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("gracefulStop did not force-stop the server")
	}
	select {
	case err := <-callErr:
		if err == nil {
			t.Fatal("blocking RPC completed normally after forced server stop")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("blocking RPC did not finish after forced server stop")
	}
	select {
	case err := <-serveErr:
		if err != nil {
			t.Fatalf("gRPC server returned an error after stop: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("gRPC server did not stop")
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
