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

package store

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
)

func TestServiceSecretResolverUsesObjectStoreNamespaceAndName(t *testing.T) {
	client := fake.NewSimpleClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: mustSecretName(t, "store-a-ns", "store-a", ""), Namespace: cositypes.DefaultNamespace},
		Data: map[string][]byte{
			cositypes.ServiceKeyAccessKey:   []byte("A"),
			cositypes.ServiceKeySecretKey:   []byte("S"),
			cositypes.ServiceKeyIAMEndpoint: []byte("https://iam.example"),
			cositypes.ServiceKeyS3Endpoint:  []byte("https://s3.example"),
		},
	})
	resolver := NewServiceSecretResolver(client.CoreV1().Secrets(cositypes.DefaultNamespace))

	cfg, err := resolver.Resolve(context.Background(), map[string]string{
		cositypes.ParameterObjectStore: "store-a-ns/store-a",
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AccessKey != "A" || cfg.IAMEndpoint != "https://iam.example" || cfg.S3Endpoint != "https://s3.example" {
		t.Errorf("unexpected service config: %+v", cfg)
	}
}

func TestServiceSecretResolverSeparatesSameObjectStoreNameAcrossNamespaces(t *testing.T) {
	client := fake.NewSimpleClientset(
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: mustSecretName(t, "team-a", "store-a", ""), Namespace: cositypes.DefaultNamespace},
			Data: map[string][]byte{
				cositypes.ServiceKeyAccessKey:   []byte("A"),
				cositypes.ServiceKeySecretKey:   []byte("S"),
				cositypes.ServiceKeyIAMEndpoint: []byte("https://iam-a.example"),
				cositypes.ServiceKeyS3Endpoint:  []byte("https://s3-a.example"),
			},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: mustSecretName(t, "team-b", "store-a", ""), Namespace: cositypes.DefaultNamespace},
			Data: map[string][]byte{
				cositypes.ServiceKeyAccessKey:   []byte("B"),
				cositypes.ServiceKeySecretKey:   []byte("T"),
				cositypes.ServiceKeyIAMEndpoint: []byte("https://iam-b.example"),
				cositypes.ServiceKeyS3Endpoint:  []byte("https://s3-b.example"),
			},
		},
	)
	resolver := NewServiceSecretResolver(client.CoreV1().Secrets(cositypes.DefaultNamespace))

	for ref, want := range map[string]string{
		"team-a/store-a": "A",
		"team-b/store-a": "B",
	} {
		cfg, err := resolver.Resolve(context.Background(), map[string]string{
			cositypes.ParameterObjectStore: ref,
		})
		if err != nil {
			t.Fatalf("resolve %q: %v", ref, err)
		}
		if cfg.AccessKey != want {
			t.Errorf("resolve %q returned access key %q, want %q", ref, cfg.AccessKey, want)
		}
	}
}

func TestServiceSecretNameDisambiguatesNamespaceNameCollisions(t *testing.T) {
	first, err := ServiceSecretName("team", "x-prod", "")
	if err != nil {
		t.Fatal(err)
	}
	second, err := ServiceSecretName("team-x", "prod", "")
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatalf("ObjectStore references resolved to the same Secret name: %q", first)
	}
}

func TestServiceSecretNameValues(t *testing.T) {
	tests := []struct {
		name    string
		project string
		want    string
	}{
		{"no project", "", "svc-cosi-team-prod-71879f889fcf"},
		{"project a", "proj-a", "svc-cosi-team-prod-1ea8a668aac3"},
		{"project b", "proj-b", "svc-cosi-team-prod-800a208929b0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ServiceSecretName("team", "prod", tt.project)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("ServiceSecretName(team, prod, %q) = %q, want %q", tt.project, got, tt.want)
			}
		})
	}
}

func TestServiceSecretResolverSelectsSecretByProject(t *testing.T) {
	withAccessKey := func(name, accessKey string) *corev1.Secret {
		secret := namedSecret(name)
		secret.Data[cositypes.ServiceKeyAccessKey] = []byte(accessKey)
		return secret
	}
	client := fake.NewSimpleClientset(
		withAccessKey(mustSecretName(t, "team", "prod", ""), "none"),
		withAccessKey(mustSecretName(t, "team", "prod", "proj-a"), "A"),
		withAccessKey(mustSecretName(t, "team", "prod", "proj-b"), "B"),
	)
	resolver := NewServiceSecretResolver(client.CoreV1().Secrets(cositypes.DefaultNamespace))

	tests := []struct {
		name    string
		project string
		want    string
	}{
		{"no project", "", "none"},
		{"project a", "proj-a", "A"},
		{"project b", "proj-b", "B"},
		{"surrounding spaces are ignored", " proj-a ", "A"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := resolver.Resolve(context.Background(), map[string]string{
				cositypes.ParameterObjectStore: "team/prod",
				cositypes.ParameterProject:     tt.project,
			})
			if err != nil {
				t.Fatal(err)
			}
			if cfg.AccessKey != tt.want {
				t.Errorf("access key = %q, want %q", cfg.AccessKey, tt.want)
			}
		})
	}

	_, err := resolver.Resolve(context.Background(), map[string]string{
		cositypes.ParameterObjectStore: "team/prod",
		cositypes.ParameterProject:     "proj-c",
	})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("a project without a Secret must not fall back to another Secret, got %v", err)
	}
}

func TestServiceSecretResolverDoesNotUseLegacyName(t *testing.T) {
	client := fake.NewSimpleClientset(namedSecret("svc-cosi-team-x-prod"))
	resolver := NewServiceSecretResolver(client.CoreV1().Secrets(cositypes.DefaultNamespace))
	if _, err := resolver.Resolve(context.Background(), map[string]string{cositypes.ParameterObjectStore: "team/x-prod"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a Secret without the collision-safe name must not resolve, got %v", err)
	}
}

func TestServiceSecretNameRejectsOversizedName(t *testing.T) {
	_, err := ServiceSecretName("team", strings.Repeat("a", 230), "")
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("oversized service Secret name code = %v, want %v: %v", status.Code(err), codes.InvalidArgument, err)
	}
	if !strings.Contains(err.Error(), "longer than 253 characters") {
		t.Fatalf("oversized service Secret error = %v, want a clear length error", err)
	}
}

func TestServiceSecretNameAllowsNamesOverLegacyLimit(t *testing.T) {
	name, err := ServiceSecretName("team", strings.Repeat("a", 100), "")
	if err != nil {
		t.Fatalf("a Secret name within Kubernetes' 253-character limit was rejected: %v", err)
	}
	if len(name) <= 63 {
		t.Fatalf("test name did not exceed the legacy limit: %q", name)
	}
}

func TestServiceSecretResolverRejectsInvalidReference(t *testing.T) {
	resolver := NewServiceSecretResolver(fake.NewSimpleClientset().CoreV1().Secrets(cositypes.DefaultNamespace))
	if _, err := resolver.Resolve(context.Background(), map[string]string{
		cositypes.ParameterObjectStore: "store-a",
	}); err == nil {
		t.Fatal("expected invalid ObjectStore reference")
	}
}

func TestServiceSecretResolverRequiresASecretClient(t *testing.T) {
	if _, err := NewServiceSecretResolver(nil).Resolve(context.Background(), serviceParameters()); err == nil {
		t.Fatal("Resolve without a Secret client succeeded")
	}
}

// TestServiceSecretResolverRejectsOversizedNameBeforeReading checks that a reference
// whose Secret name is too long fails as an invalid argument, without reading anything.
func TestServiceSecretResolverRejectsOversizedNameBeforeReading(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		t.Error("the resolver read a Secret for a reference whose name is too long")
		return true, nil, errors.New("unexpected read")
	})
	resolver := NewServiceSecretResolver(client.CoreV1().Secrets(cositypes.DefaultNamespace))

	_, err := resolver.Resolve(context.Background(), map[string]string{
		cositypes.ParameterObjectStore: "team/" + strings.Repeat("a", 230),
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("code = %v, want InvalidArgument: %v", status.Code(err), err)
	}
}

// TestServiceSecretResolverReportsReadFailuresAsNeither checks that an API failure is
// not mistaken for a missing or an incomplete credential.
func TestServiceSecretResolverReportsReadFailuresAsNeither(t *testing.T) {
	boom := errors.New("apiserver unavailable")
	client := fake.NewSimpleClientset()
	client.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, boom
	})

	_, err := NewServiceSecretResolver(client.CoreV1().Secrets(cositypes.DefaultNamespace)).
		Resolve(context.Background(), serviceParameters())
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the read failure", err)
	}
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrNotReady) {
		t.Fatalf("a read failure must not look like a missing or incomplete credential: %v", err)
	}
}

func namedSecret(name string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cositypes.DefaultNamespace},
		Data: map[string][]byte{
			cositypes.ServiceKeyAccessKey:   []byte("A"),
			cositypes.ServiceKeySecretKey:   []byte("S"),
			cositypes.ServiceKeyIAMEndpoint: []byte("https://iam.example"),
			cositypes.ServiceKeyS3Endpoint:  []byte("https://s3.example"),
		},
	}
}

func mustSecretName(t *testing.T, namespace, name, project string) string {
	t.Helper()
	n, err := ServiceSecretName(namespace, name, project)
	if err != nil {
		t.Fatal(err)
	}
	return n
}
