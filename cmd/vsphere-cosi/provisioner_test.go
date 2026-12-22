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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"k8s.io/client-go/rest"

	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
)

// fakeAPIServer answers every request with an empty Secret list and reports each request
// path. The Secret watcher lists Secrets as soon as it starts, so the first path shows
// which namespace the provisioner watches.
func fakeAPIServer(t *testing.T) (*rest.Config, <-chan string) {
	t.Helper()
	paths := make(chan string, 64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case paths <- r.URL.Path:
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"SecretList","metadata":{},"items":[]}`))
	}))
	t.Cleanup(srv.Close)
	return &rest.Config{Host: srv.URL}, paths
}

// firstSecretRequest builds a provisioner against cfg and returns the path of the first
// request the Secret watcher makes. It fails the test if no request arrives in time.
func firstSecretRequest(t *testing.T, cfg *rest.Config, paths <-chan string) string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	options := driverOptions{
		kubernetesClientQPS:   kubernetesClientQPS,
		kubernetesClientBurst: kubernetesClientBurst,
	}
	if _, err := newProvisionerForConfig(ctx, zap.NewNop().Sugar(), options, cfg); err != nil {
		t.Fatalf("newProvisionerForConfig: %v", err)
	}
	return awaitFirstSecretRequest(t, paths)
}

// awaitFirstSecretRequest returns the path of the first request the Secret watcher makes
// to the fake API server. It fails the test if no request arrives in time.
func awaitFirstSecretRequest(t *testing.T, paths <-chan string) string {
	t.Helper()
	select {
	case path := <-paths:
		return path
	case <-time.After(10 * time.Second):
		t.Fatal("the Secret watcher never contacted the API server")
	}
	return ""
}

// TestNewProvisionerForConfigWatchesPodNamespace checks that Secrets are read from the
// namespace the pod runs in, and that the client rate limits from the options are applied.
func TestNewProvisionerForConfigWatchesPodNamespace(t *testing.T) {
	t.Setenv("POD_NAMESPACE", "svc-cosi-test")
	cfg, paths := fakeAPIServer(t)

	path := firstSecretRequest(t, cfg, paths)
	if !strings.Contains(path, "/namespaces/svc-cosi-test/secrets") {
		t.Fatalf("Secret watcher requested %q, want the POD_NAMESPACE Secrets", path)
	}
	if cfg.QPS != kubernetesClientQPS || cfg.Burst != kubernetesClientBurst {
		t.Fatalf("client limits = %v/%d, want %d/%d",
			cfg.QPS, cfg.Burst, kubernetesClientQPS, kubernetesClientBurst)
	}
}

// TestNewProvisionerForConfigDefaultsNamespace checks the namespace used when the pod
// does not set POD_NAMESPACE, which is the legacy manifest default.
func TestNewProvisionerForConfigDefaultsNamespace(t *testing.T) {
	t.Setenv("POD_NAMESPACE", "")
	cfg, paths := fakeAPIServer(t)

	path := firstSecretRequest(t, cfg, paths)
	if want := "/namespaces/" + cositypes.DefaultNamespace + "/secrets"; !strings.Contains(path, want) {
		t.Fatalf("Secret watcher requested %q, want %q", path, want)
	}
}

// TestNewProvisionerUsesInClusterConfig runs the in-cluster entry point with the
// configuration loader replaced by the fake API server.
func TestNewProvisionerUsesInClusterConfig(t *testing.T) {
	t.Setenv("POD_NAMESPACE", "svc-cosi-test")
	cfg, paths := fakeAPIServer(t)
	original := inClusterConfig
	inClusterConfig = func() (*rest.Config, error) { return cfg, nil }
	t.Cleanup(func() { inClusterConfig = original })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	options := driverOptions{
		kubernetesClientQPS:   kubernetesClientQPS,
		kubernetesClientBurst: kubernetesClientBurst,
	}
	if _, err := newProvisioner(ctx, zap.NewNop().Sugar(), options); err != nil {
		t.Fatalf("newProvisioner: %v", err)
	}
	if path := awaitFirstSecretRequest(t, paths); !strings.Contains(path, "/namespaces/svc-cosi-test/secrets") {
		t.Fatalf("Secret watcher requested %q, want the POD_NAMESPACE Secrets", path)
	}
}

// TestNewProvisionerForConfigRejectsUnusableConfig checks that a configuration the
// Kubernetes client cannot use is reported as an error.
func TestNewProvisionerForConfigRejectsUnusableConfig(t *testing.T) {
	options := driverOptions{
		kubernetesClientQPS:   kubernetesClientQPS,
		kubernetesClientBurst: kubernetesClientBurst,
	}
	// A control character makes the host an invalid URL.
	_, err := newProvisionerForConfig(context.Background(), zap.NewNop().Sugar(), options,
		&rest.Config{Host: "http://\x7f"})
	if err == nil || !strings.Contains(err.Error(), "unable to create the Kubernetes client") {
		t.Fatalf("newProvisionerForConfig error = %v, want the Kubernetes client error", err)
	}
}
