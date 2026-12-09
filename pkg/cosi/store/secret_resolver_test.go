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
	"k8s.io/client-go/kubernetes/fake"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
)

func TestServiceSecretResolverUsesObjectStoreNamespaceAndName(t *testing.T) {
	client := fake.NewSimpleClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "svc-cosi-store-a-ns-store-a", Namespace: cositypes.DefaultNamespace, Annotations: map[string]string{cositypes.AnnotationObjectStore: "store-a-ns/store-a"}},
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
			ObjectMeta: metav1.ObjectMeta{Name: "svc-cosi-team-a-store-a", Namespace: cositypes.DefaultNamespace, Annotations: map[string]string{cositypes.AnnotationObjectStore: "team-a/store-a"}},
			Data: map[string][]byte{
				cositypes.ServiceKeyAccessKey:   []byte("A"),
				cositypes.ServiceKeySecretKey:   []byte("S"),
				cositypes.ServiceKeyIAMEndpoint: []byte("https://iam-a.example"),
				cositypes.ServiceKeyS3Endpoint:  []byte("https://s3-a.example"),
			},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "svc-cosi-team-b-store-a", Namespace: cositypes.DefaultNamespace, Annotations: map[string]string{cositypes.AnnotationObjectStore: "team-b/store-a"}},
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
	first, err := serviceSecretName("team", "x-prod")
	if err != nil {
		t.Fatal(err)
	}
	second, err := serviceSecretName("team-x", "prod")
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatalf("ObjectStore references resolved to the same Secret name: %q", first)
	}
}

func TestServiceSecretResolverPrefersCollisionSafeName(t *testing.T) {
	objectStoreNamespace, objectStoreName := "team", "x-prod"
	collisionSafeName, err := serviceSecretName(objectStoreNamespace, objectStoreName)
	if err != nil {
		t.Fatal(err)
	}
	legacyName := legacyServiceSecretName(objectStoreNamespace, objectStoreName)
	client := fake.NewSimpleClientset(
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: legacyName, Namespace: cositypes.DefaultNamespace},
			Data: map[string][]byte{
				cositypes.ServiceKeyAccessKey:   []byte("legacy"),
				cositypes.ServiceKeySecretKey:   []byte("legacy-secret"),
				cositypes.ServiceKeyIAMEndpoint: []byte("https://iam.legacy.example"),
				cositypes.ServiceKeyS3Endpoint:  []byte("https://s3.legacy.example"),
			},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: collisionSafeName, Namespace: cositypes.DefaultNamespace},
			Data: map[string][]byte{
				cositypes.ServiceKeyAccessKey:   []byte("canonical"),
				cositypes.ServiceKeySecretKey:   []byte("canonical-secret"),
				cositypes.ServiceKeyIAMEndpoint: []byte("https://iam.canonical.example"),
				cositypes.ServiceKeyS3Endpoint:  []byte("https://s3.canonical.example"),
			},
		},
	)
	resolver := NewServiceSecretResolver(client.CoreV1().Secrets(cositypes.DefaultNamespace))

	cfg, err := resolver.Resolve(context.Background(), map[string]string{
		cositypes.ParameterObjectStore: objectStoreNamespace + "/" + objectStoreName,
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AccessKey != "canonical" {
		t.Fatalf("resolver used the legacy Secret despite the canonical Secret being present: %q", cfg.AccessKey)
	}
}

func TestServiceSecretNameRejectsOversizedName(t *testing.T) {
	_, err := serviceSecretName("team", strings.Repeat("a", 54))
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("oversized service Secret name code = %v, want %v: %v", status.Code(err), codes.InvalidArgument, err)
	}
	if !strings.Contains(err.Error(), "longer than 63 characters") {
		t.Fatalf("oversized service Secret error = %v, want a clear length error", err)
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

func legacySecret(name string, annotations map[string]string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cositypes.DefaultNamespace, Annotations: annotations},
		Data: map[string][]byte{
			cositypes.ServiceKeyAccessKey:   []byte("A"),
			cositypes.ServiceKeySecretKey:   []byte("S"),
			cositypes.ServiceKeyIAMEndpoint: []byte("https://iam.example"),
			cositypes.ServiceKeyS3Endpoint:  []byte("https://s3.example"),
		},
	}
}

func TestServiceSecretResolverIgnoresLegacySecretOfAnotherObjectStore(t *testing.T) {
	// svc-cosi-a-b-c is the legacy name for both a-b/c and a/b-c.
	client := fake.NewSimpleClientset(legacySecret("svc-cosi-a-b-c",
		map[string]string{cositypes.AnnotationObjectStore: "a-b/c"}))
	resolver := NewServiceSecretResolver(client.CoreV1().Secrets(cositypes.DefaultNamespace))

	if _, err := resolver.Resolve(context.Background(), map[string]string{cositypes.ParameterObjectStore: "a/b-c"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound for the other store's Secret, got %v", err)
	}
	if _, err := resolver.Resolve(context.Background(), map[string]string{cositypes.ParameterObjectStore: "a-b/c"}); err != nil {
		t.Fatalf("owner must still resolve: %v", err)
	}
}

func TestServiceSecretResolverFallsBackToLegacyWhenHashedNameIsTooLong(t *testing.T) {
	ns, name := strings.Repeat("n", 24), strings.Repeat("s", 24) // legacy 58 chars, hashed 71
	legacy := cositypes.ServiceSecretPrefix + "-" + ns + "-" + name
	if len(legacy) > 63 {
		t.Fatalf("test setup: legacy name is %d characters", len(legacy))
	}
	client := fake.NewSimpleClientset(legacySecret(legacy, map[string]string{cositypes.AnnotationObjectStore: ns + "/" + name}))
	resolver := NewServiceSecretResolver(client.CoreV1().Secrets(cositypes.DefaultNamespace))

	if _, err := resolver.Resolve(context.Background(), map[string]string{cositypes.ParameterObjectStore: ns + "/" + name}); err != nil {
		t.Fatalf("existing legacy Secret must keep working: %v", err)
	}
}

func TestServiceSecretResolverIgnoresUnannotatedLegacySecret(t *testing.T) {
	client := fake.NewSimpleClientset(legacySecret("svc-cosi-a-b-c", nil))
	resolver := NewServiceSecretResolver(client.CoreV1().Secrets(cositypes.DefaultNamespace))
	for _, ref := range []string{"a-b/c", "a/b-c"} {
		if _, err := resolver.Resolve(context.Background(), map[string]string{cositypes.ParameterObjectStore: ref}); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: want ErrNotFound for an unannotated legacy Secret, got %v", ref, err)
		}
	}
}
