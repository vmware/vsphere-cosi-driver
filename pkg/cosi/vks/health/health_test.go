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

package health

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestHandler(t *testing.T) {
	tests := []struct {
		name   string
		ready  bool
		method string
		path   string
		want   int
	}{
		{name: "liveness before ready", method: http.MethodGet, path: LivenessPath, want: http.StatusOK},
		{name: "liveness after ready", ready: true, method: http.MethodGet, path: LivenessPath, want: http.StatusOK},
		{name: "readiness before ready", method: http.MethodGet, path: ReadinessPath, want: http.StatusServiceUnavailable},
		{name: "readiness after ready", ready: true, method: http.MethodGet, path: ReadinessPath, want: http.StatusOK},
		{name: "unknown path", method: http.MethodGet, path: "/other", want: http.StatusNotFound},
		{name: "wrong method", method: http.MethodPost, path: LivenessPath, want: http.StatusMethodNotAllowed},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := NewServer()
			server.SetReady(tc.ready)

			recorder := httptest.NewRecorder()
			server.Handler().ServeHTTP(recorder, httptest.NewRequest(tc.method, tc.path, nil))

			if recorder.Code != tc.want {
				t.Fatalf("%s %s = %d, want %d", tc.method, tc.path, recorder.Code, tc.want)
			}
		})
	}
}

func TestReadinessFollowsSetReady(t *testing.T) {
	server := NewServer()
	get := func() int {
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, ReadinessPath, nil))
		return recorder.Code
	}

	if got := get(); got != http.StatusServiceUnavailable {
		t.Fatalf("new server readiness = %d, want %d", got, http.StatusServiceUnavailable)
	}
	server.SetReady(true)
	if got := get(); got != http.StatusOK {
		t.Fatalf("readiness after SetReady(true) = %d, want %d", got, http.StatusOK)
	}
	server.SetReady(false)
	if got := get(); got != http.StatusServiceUnavailable {
		t.Fatalf("readiness after SetReady(false) = %d, want %d", got, http.StatusServiceUnavailable)
	}
}

func TestRunServesUntilCancelled(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("unable to listen: %v", err)
	}
	server := NewServer()
	server.SetReady(true)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- server.Run(ctx, listener) }()

	response, err := http.Get("http://" + listener.Addr().String() + ReadinessPath)
	if err != nil {
		cancel()
		t.Fatalf("unable to reach the server: %v", err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		cancel()
		t.Fatalf("readiness over the network = %d, want %d", response.StatusCode, http.StatusOK)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v after cancellation, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after the context was cancelled")
	}
}
