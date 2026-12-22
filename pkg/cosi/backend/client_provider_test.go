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

package backend

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/store"
	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
)

// resolverFunc adapts a function to store.ServiceResolver.
type resolverFunc func(context.Context, map[string]string) (*store.ServiceConfig, error)

func (f resolverFunc) Resolve(ctx context.Context, parameters map[string]string) (*store.ServiceConfig, error) {
	return f(ctx, parameters)
}

// selfSignedCAPEM returns a throwaway self-signed CA certificate in PEM form.
func selfSignedCAPEM(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "backend test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// certificatePEM encodes a certificate as a CA bundle.
func certificatePEM(cert *x509.Certificate) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
}

func TestNewObjectStoreBackendRejectsCAWithoutCertificates(t *testing.T) {
	tests := []struct {
		name string
		ca   []byte
	}{
		{name: "not PEM", ca: []byte("not a certificate")},
		{name: "PEM block without certificate data", ca: []byte("-----BEGIN CERTIFICATE-----\n-----END CERTIFICATE-----\n")},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			be, err := NewObjectStoreBackend(&store.ServiceConfig{
				AccessKey: "access", SecretKey: "secret",
				IAMEndpoint: "http://iam.example", S3Endpoint: "http://s3.example", Region: "us-east-1",
				CA: tc.ca,
			})
			if err == nil || be != nil {
				t.Fatalf("NewObjectStoreBackend = %v, %v; want an error for the CA bundle", be, err)
			}
		})
	}
}

// TestHTTPClientRequiresTLS12WithCustomCA checks the TLS floor the backend keeps when it
// trusts a custom CA. A TLS 1.1 server cannot be simulated with the Go test server, so
// the floor is asserted on the configuration it is set in.
func TestHTTPClientRequiresTLS12WithCustomCA(t *testing.T) {
	client, err := newHTTPClient(selfSignedCAPEM(t))
	if err != nil {
		t.Fatal(err)
	}
	transport, ok := client.Transport.(*http.Transport)
	if !ok || transport.TLSClientConfig == nil {
		t.Fatalf("transport = %T, want an *http.Transport with a TLS configuration", client.Transport)
	}
	if got := transport.TLSClientConfig.MinVersion; got != tls.VersionTLS12 {
		t.Fatalf("MinVersion = %#x, want TLS 1.2 (%#x)", got, tls.VersionTLS12)
	}
	if transport.TLSClientConfig.RootCAs == nil {
		t.Fatal("RootCAs is nil; the custom CA is not trusted")
	}
}

// newQuietTLSServer starts a TLS test server whose handshake failures are not logged.
func newQuietTLSServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(handler)
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}

// TestBackendTrustsOnlyTheConfiguredCA serves S3 over TLS with a certificate that only
// the configured CA vouches for. The backend must reach the endpoint with that CA, and
// must refuse it when the CA is unrelated or when the system roots are used instead.
func TestBackendTrustsOnlyTheConfiguredCA(t *testing.T) {
	server := newQuietTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	tests := []struct {
		name    string
		ca      []byte
		trusted bool
	}{
		{name: "configured CA", ca: certificatePEM(server.Certificate()), trusted: true},
		{name: "unrelated CA", ca: selfSignedCAPEM(t)},
		{name: "system roots only"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			be, err := NewObjectStoreBackend(&store.ServiceConfig{
				AccessKey: "access", SecretKey: "secret",
				IAMEndpoint: server.URL, S3Endpoint: server.URL, Region: "us-east-1",
				CA: tc.ca,
			})
			if err != nil {
				t.Fatal(err)
			}

			exists, err := be.BucketExists(context.Background(), "reports")
			if tc.trusted {
				if err != nil || !exists {
					t.Fatalf("BucketExists = %v, %v; want the endpoint reached", exists, err)
				}
				return
			}
			if err == nil || exists {
				t.Fatalf("BucketExists = %v, %v; want the untrusted endpoint refused", exists, err)
			}
			var verifyErr *tls.CertificateVerificationError
			if !errors.As(err, &verifyErr) {
				t.Fatalf("error = %v, want a certificate verification error", err)
			}
		})
	}
}

func TestProviderReturnsResolverErrors(t *testing.T) {
	provider := NewProvider(resolverFunc(func(context.Context, map[string]string) (*store.ServiceConfig, error) {
		return nil, fmt.Errorf("secret not written yet: %w", store.ErrNotReady)
	}))

	be, err := provider.ForObjectStore(context.Background(), map[string]string{cositypes.ParameterObjectStore: "rapid/os"})
	if be != nil || !errors.Is(err, store.ErrNotReady) {
		t.Fatalf("ForObjectStore = %v, %v; want the resolver's ErrNotReady", be, err)
	}
}

// TestProviderDoesNotCacheFailedBuilds checks that a configuration which cannot build a
// client is not remembered, so the same ObjectStore works as soon as it is corrected.
func TestProviderDoesNotCacheFailedBuilds(t *testing.T) {
	parameters := map[string]string{cositypes.ParameterObjectStore: "rapid/os"}
	resolver := &rotatingResolver{cfg: &store.ServiceConfig{
		AccessKey: "access", SecretKey: "secret",
		IAMEndpoint: "http://iam.example", S3Endpoint: "http://s3.example", Region: "us-east-1",
		CA: []byte("not a certificate"),
	}}
	provider := NewProvider(resolver)

	if _, err := provider.ForObjectStore(context.Background(), parameters); err == nil {
		t.Fatal("a backend was built from an unreadable CA")
	}

	resolver.cfg = &store.ServiceConfig{
		AccessKey: "access", SecretKey: "secret",
		IAMEndpoint: "http://iam.example", S3Endpoint: "http://s3.example", Region: "us-east-1",
		CA: selfSignedCAPEM(t),
	}
	if _, err := provider.ForObjectStore(context.Background(), parameters); err != nil {
		t.Fatalf("the corrected configuration was not accepted: %v", err)
	}
}

// TestProviderRebuildsWhenAnyServiceFieldChanges checks that a rotated key, a moved
// endpoint, a new region or a new CA each replace the cached client, and that an
// unchanged configuration keeps it.
func TestProviderRebuildsWhenAnyServiceFieldChanges(t *testing.T) {
	base := store.ServiceConfig{
		AccessKey: "access", SecretKey: "secret",
		IAMEndpoint: "http://iam.example", S3Endpoint: "http://s3.example",
		Region: "us-east-1", CA: selfSignedCAPEM(t),
	}
	otherCA := selfSignedCAPEM(t)

	tests := []struct {
		name   string
		change func(*store.ServiceConfig)
	}{
		{name: "access key", change: func(c *store.ServiceConfig) { c.AccessKey = "access-2" }},
		{name: "secret key", change: func(c *store.ServiceConfig) { c.SecretKey = "secret-2" }},
		{name: "IAM endpoint", change: func(c *store.ServiceConfig) { c.IAMEndpoint = "http://iam-2.example" }},
		{name: "S3 endpoint", change: func(c *store.ServiceConfig) { c.S3Endpoint = "http://s3-2.example" }},
		{name: "region", change: func(c *store.ServiceConfig) { c.Region = "eu-west-1" }},
		{name: "CA bundle", change: func(c *store.ServiceConfig) { c.CA = otherCA }},
	}

	parameters := map[string]string{cositypes.ParameterObjectStore: "rapid/os"}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			initial := base
			resolver := &rotatingResolver{cfg: &initial}
			provider := NewProvider(resolver)

			first, err := provider.ForObjectStore(context.Background(), parameters)
			if err != nil {
				t.Fatal(err)
			}
			changed := base
			tc.change(&changed)
			resolver.cfg = &changed
			rotated, err := provider.ForObjectStore(context.Background(), parameters)
			if err != nil {
				t.Fatal(err)
			}
			if rotated == first {
				t.Fatal("the cached client survived the change")
			}
			again, err := provider.ForObjectStore(context.Background(), parameters)
			if err != nil {
				t.Fatal(err)
			}
			if again != rotated {
				t.Fatal("an unchanged configuration rebuilt the client")
			}
		})
	}
}

// TestProviderConcurrentFirstRequestsShareOneBackend starts many first requests for one
// ObjectStore at once. Each may build a client while the cache is still empty, but all
// of them must end up with the single backend that is cached. Scheduling decides how
// many callers race, so each round uses a fresh provider and several rounds run.
func TestProviderConcurrentFirstRequestsShareOneBackend(t *testing.T) {
	resolver := &rotatingResolver{cfg: &store.ServiceConfig{
		AccessKey: "access", SecretKey: "secret",
		IAMEndpoint: "http://iam.example", S3Endpoint: "http://s3.example", Region: "us-east-1",
	}}
	parameters := map[string]string{cositypes.ParameterObjectStore: "rapid/os"}
	const callers, rounds = 32, 8

	for round := range rounds {
		provider := NewProvider(resolver)
		var (
			wg      sync.WaitGroup
			start   = make(chan struct{})
			results = make([]ObjectStoreBackend, callers)
			errs    = make([]error, callers)
		)
		for i := range callers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				results[i], errs[i] = provider.ForObjectStore(context.Background(), parameters)
			}()
		}
		close(start)
		wg.Wait()

		for i := range callers {
			if errs[i] != nil {
				t.Fatalf("round %d, caller %d: %v", round, i, errs[i])
			}
			if results[i] != results[0] {
				t.Fatalf("round %d, caller %d got a different backend from caller 0", round, i)
			}
		}
	}
}
