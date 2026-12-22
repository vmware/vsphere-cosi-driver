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
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestParseOptions(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		want    string
		wantErr bool
	}{
		{name: "default address", want: defaultHealthProbeBindAddress},
		{name: "custom address", args: []string{"--health-probe-bind-address=127.0.0.1:9000"}, want: "127.0.0.1:9000"},
		{name: "empty address", args: []string{"--health-probe-bind-address="}, wantErr: true},
		{name: "unexpected argument", args: []string{"extra"}, wantErr: true},
		{name: "unknown flag", args: []string{"--unknown"}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseOptions(tc.args)
			if (err != nil) != tc.wantErr {
				t.Fatalf("parseOptions(%q) error = %v, wantErr %v", tc.args, err, tc.wantErr)
			}
			if err == nil && got.healthProbeBindAddress != tc.want {
				t.Fatalf("parseOptions(%q) address = %q, want %q", tc.args, got.healthProbeBindAddress, tc.want)
			}
		})
	}
}

func TestProbesHandler(t *testing.T) {
	tests := []struct {
		name   string
		ready  bool
		method string
		path   string
		want   int
	}{
		{name: "liveness before ready", method: http.MethodGet, path: livenessPath, want: http.StatusOK},
		{name: "liveness after ready", ready: true, method: http.MethodGet, path: livenessPath, want: http.StatusOK},
		{name: "readiness before ready", method: http.MethodGet, path: readinessPath, want: http.StatusServiceUnavailable},
		{name: "readiness after ready", ready: true, method: http.MethodGet, path: readinessPath, want: http.StatusOK},
		{name: "unknown path", method: http.MethodGet, path: "/other", want: http.StatusNotFound},
		{name: "wrong method", method: http.MethodPost, path: livenessPath, want: http.StatusMethodNotAllowed},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var p probes
			p.ready.Store(tc.ready)

			recorder := httptest.NewRecorder()
			p.handler().ServeHTTP(recorder, httptest.NewRequest(tc.method, tc.path, nil))

			if recorder.Code != tc.want {
				t.Fatalf("%s %s = %d, want %d", tc.method, tc.path, recorder.Code, tc.want)
			}
		})
	}
}

func TestReadinessFollowsReady(t *testing.T) {
	var p probes
	get := func() int {
		recorder := httptest.NewRecorder()
		p.handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, readinessPath, nil))
		return recorder.Code
	}

	if got := get(); got != http.StatusServiceUnavailable {
		t.Fatalf("new probes readiness = %d, want %d", got, http.StatusServiceUnavailable)
	}
	p.ready.Store(true)
	if got := get(); got != http.StatusOK {
		t.Fatalf("readiness once ready = %d, want %d", got, http.StatusOK)
	}
	p.ready.Store(false)
	if got := get(); got != http.StatusServiceUnavailable {
		t.Fatalf("readiness after ready is cleared = %d, want %d", got, http.StatusServiceUnavailable)
	}
}

func TestServeUntilCancelled(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("unable to listen: %v", err)
	}
	var p probes
	p.ready.Store(true)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, listener, p.handler()) }()

	response, err := http.Get("http://" + listener.Addr().String() + readinessPath)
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
			t.Fatalf("serve returned %v after cancellation, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not return after the context was cancelled")
	}
}

// closeFailingListener fails Close after closing the listener it wraps.
type closeFailingListener struct {
	net.Listener
}

func (l closeFailingListener) Close() error {
	_ = l.Listener.Close()
	return errors.New("close failed")
}

func TestServeReportsFailures(t *testing.T) {
	t.Run("a failed listener is reported before cancellation", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("unable to listen: %v", err)
		}
		_ = listener.Close()

		var p probes
		err = serve(context.Background(), listener, p.handler())
		if err == nil || !strings.Contains(err.Error(), "health server stopped") {
			t.Fatalf("serve over a closed listener = %v, want a health server stopped error", err)
		}
	})

	t.Run("a failed shutdown is reported after cancellation", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("unable to listen: %v", err)
		}
		var p probes
		p.ready.Store(true)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- serve(ctx, closeFailingListener{listener}, p.handler()) }()

		// Wait until the server is accepting, so that Shutdown closes the listener.
		client := &http.Client{Timeout: 10 * time.Second}
		response, err := client.Get("http://" + listener.Addr().String() + readinessPath)
		if err != nil {
			cancel()
			t.Fatalf("unable to reach the server: %v", err)
		}
		_ = response.Body.Close()

		cancel()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "unable to shut down the health server") {
				t.Fatalf("serve after cancellation = %v, want a shutdown error", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("serve did not return after the context was cancelled")
		}
	})
}
