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
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
)

func newSecrets(objects ...*corev1.Secret) SecretClient {
	client := fake.NewSimpleClientset()
	for _, secret := range objects {
		if _, err := client.CoreV1().Secrets(cositypes.DefaultNamespace).Create(
			context.Background(), secret, metav1.CreateOptions{}); err != nil {
			panic(err)
		}
	}
	return client.CoreV1().Secrets(cositypes.DefaultNamespace)
}

func serviceSecret(t *testing.T, data map[string]string) *corev1.Secret {
	t.Helper()
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: mustSecretName(t, "team-a", "store-a", ""),
	}}
	secret.Data = map[string][]byte{}
	for key, value := range data {
		secret.Data[key] = []byte(value)
	}
	return secret
}

func serviceParameters() map[string]string {
	return map[string]string{cositypes.ParameterObjectStore: "team-a/store-a"}
}

func completeService() map[string]string {
	return map[string]string{
		cositypes.ServiceKeyAccessKey:   "AKIA",
		cositypes.ServiceKeySecretKey:   "secret\n", // a trailing newline is common in hand-made Secrets
		cositypes.ServiceKeyIAMEndpoint: "https://iam.example:8443",
		cositypes.ServiceKeyS3Endpoint:  "http://s3.example",
	}
}

func TestResolveService(t *testing.T) {
	secrets := newSecrets(serviceSecret(t, completeService()))
	cfg, err := NewServiceSecretResolver(secrets).Resolve(context.Background(), serviceParameters())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AccessKey != "AKIA" || cfg.SecretKey != "secret" || cfg.IAMEndpoint != "https://iam.example:8443" ||
		cfg.S3Endpoint != "http://s3.example" {
		t.Errorf("unexpected config: %+v", cfg)
	}
	if cfg.Region != cositypes.DefaultRegion {
		t.Errorf("region = %q, want the default %q", cfg.Region, cositypes.DefaultRegion)
	}
}

func TestResolveServiceNotFound(t *testing.T) {
	_, err := NewServiceSecretResolver(newSecrets()).Resolve(context.Background(), serviceParameters())
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestResolveServiceIncomplete(t *testing.T) {
	cases := map[string]func(map[string]string){
		"no access key":   func(d map[string]string) { delete(d, cositypes.ServiceKeyAccessKey) },
		"empty secret":    func(d map[string]string) { d[cositypes.ServiceKeySecretKey] = " " },
		"no iam endpoint": func(d map[string]string) { delete(d, cositypes.ServiceKeyIAMEndpoint) },
		"no s3 endpoint":  func(d map[string]string) { delete(d, cositypes.ServiceKeyS3Endpoint) },
		"bad scheme":      func(d map[string]string) { d[cositypes.ServiceKeyS3Endpoint] = "ftp://s3.example" },
		"no host":         func(d map[string]string) { d[cositypes.ServiceKeyIAMEndpoint] = "https://" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			data := completeService()
			mutate(data)
			_, err := NewServiceSecretResolver(newSecrets(serviceSecret(t, data))).
				Resolve(context.Background(), serviceParameters())
			if !errors.Is(err, ErrNotReady) {
				t.Fatalf("err = %v, want ErrNotReady", err)
			}
		})
	}
}

func TestCredentialStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	credentials := NewSecretCredentialStore(newSecrets())

	if _, err := credentials.Get(ctx, "ba-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	if err := credentials.Put(ctx, "ba-1", Credential{AccessKeyID: "A1", SecretKey: "S1", GrantFingerprint: "fp-1"}); err != nil {
		t.Fatal(err)
	}
	got, err := credentials.Get(ctx, "ba-1")
	if err != nil || got.AccessKeyID != "A1" || got.SecretKey != "S1" || got.GrantFingerprint != "fp-1" {
		t.Fatalf("got %+v, %v", got, err)
	}

	// Put replaces an existing credential.
	if err := credentials.Put(ctx, "ba-1", Credential{AccessKeyID: "A2", SecretKey: "S2", GrantFingerprint: "fp-2"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := credentials.Get(ctx, "ba-1"); got.AccessKeyID != "A2" || got.GrantFingerprint != "fp-2" {
		t.Errorf("Put must replace, got %+v", got)
	}

	if err := credentials.Delete(ctx, "ba-1"); err != nil {
		t.Fatal(err)
	}
	if err := credentials.Delete(ctx, "ba-1"); err != nil {
		t.Fatalf("Delete must be idempotent: %v", err)
	}
	if _, err := credentials.Get(ctx, "ba-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound after Delete", err)
	}
}

func TestCredentialStoreSecretName(t *testing.T) {
	secrets := newSecrets()
	if err := NewSecretCredentialStore(secrets).Put(context.Background(), "ba-uid",
		Credential{AccessKeyID: "A", SecretKey: "S", GrantFingerprint: "fp"}); err != nil {
		t.Fatal(err)
	}
	secret, err := secrets.Get(context.Background(), "cosi-cred-ba-uid", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the Secret must be named cosi-cred-ba-uid: %v", err)
	}
	if secret.Type != corev1.SecretTypeOpaque {
		t.Errorf("type = %q, want Opaque", secret.Type)
	}
}

// secretsFailing returns a Secrets client in which calls to verb fail with err. The
// objects are created first, so only the named verb is affected.
func secretsFailing(t *testing.T, verb string, err error, objects ...*corev1.Secret) SecretClient {
	t.Helper()
	client := fake.NewSimpleClientset()
	for _, object := range objects {
		if _, createErr := client.CoreV1().Secrets(cositypes.DefaultNamespace).Create(
			context.Background(), object, metav1.CreateOptions{}); createErr != nil {
			t.Fatal(createErr)
		}
	}
	client.PrependReactor(verb, "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, err
	})
	return client.CoreV1().Secrets(cositypes.DefaultNamespace)
}

// TestCredentialStoreReportsFailuresAsNotNotFound checks that a failing Secrets call is
// returned as an error, and is never mistaken for a missing credential. A missing
// credential makes the driver mint a new key, so the two must stay apart.
func TestCredentialStoreReportsFailuresAsNotNotFound(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("apiserver unavailable")
	stored := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "cosi-cred-ba-1", Namespace: cositypes.DefaultNamespace},
		Data: map[string][]byte{
			cositypes.CredentialKeyAccessKey:        []byte("A1"),
			cositypes.CredentialKeySecretKey:        []byte("S1"),
			cositypes.CredentialKeyGrantFingerprint: []byte("fp-1"),
		},
	}
	credential := Credential{AccessKeyID: "A2", SecretKey: "S2", GrantFingerprint: "fp-2"}

	tests := []struct {
		name    string
		secrets SecretClient
		call    func(CredentialStore) error
	}{
		{
			name:    "get fails",
			secrets: secretsFailing(t, "get", boom),
			call: func(c CredentialStore) error {
				_, err := c.Get(ctx, "ba-1")
				return err
			},
		},
		{
			name:    "create fails",
			secrets: secretsFailing(t, "create", boom),
			call: func(c CredentialStore) error {
				return c.Put(ctx, "ba-1", credential)
			},
		},
		{
			name:    "existing secret cannot be read before the update",
			secrets: secretsFailing(t, "get", boom, stored),
			call: func(c CredentialStore) error {
				return c.Put(ctx, "ba-1", credential)
			},
		},
		{
			name:    "existing secret cannot be updated",
			secrets: secretsFailing(t, "update", boom, stored),
			call: func(c CredentialStore) error {
				return c.Put(ctx, "ba-1", credential)
			},
		},
		{
			name:    "delete fails",
			secrets: secretsFailing(t, "delete", boom),
			call: func(c CredentialStore) error {
				return c.Delete(ctx, "ba-1")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call(NewSecretCredentialStore(tc.secrets))
			if !errors.Is(err, boom) {
				t.Fatalf("error = %v, want the API failure", err)
			}
			if IsNotFound(err) {
				t.Fatalf("an API failure was reported as not found: %v", err)
			}
		})
	}
}

func TestIsNotFoundMatchesOnlyTheNotFoundSentinel(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "sentinel", err: ErrNotFound, want: true},
		{name: "wrapped sentinel", err: fmt.Errorf("credential for %q: %w", "ba-1", ErrNotFound), want: true},
		{name: "not ready is a different condition", err: ErrNotReady, want: false},
		{name: "unrelated error", err: errors.New("boom"), want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsNotFound(tc.err); got != tc.want {
				t.Fatalf("IsNotFound(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestCredentialStoreIncompleteSecretCountsAsMissing(t *testing.T) {
	half := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "cosi-cred-ba-1"},
		Data:       map[string][]byte{cositypes.CredentialKeyAccessKey: []byte("A")},
	}
	_, err := NewSecretCredentialStore(newSecrets(half)).Get(context.Background(), "ba-1")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}
