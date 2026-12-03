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

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
)

// Credential is the key pair issued to one backend user.
type Credential struct {
	AccessKeyID      string
	SecretKey        string
	GrantFingerprint string
}

// CredentialStore keeps issued keys. The object store shows a secret key only once, in the
// CreateAccessKey response, and COSI repeats DriverGrantBucketAccess, so the driver
// needs the key again on every repeat call.
type CredentialStore interface {
	// Get returns ErrNotFound when nothing is stored.
	Get(ctx context.Context, user string) (*Credential, error)
	Put(ctx context.Context, user string, credential Credential) error
	// Delete is idempotent.
	Delete(ctx context.Context, user string) error
}

type secretCredentialStore struct {
	secrets SecretClient
}

// NewSecretCredentialStore keeps one Secret per user, named cosi-cred-<user>.
func NewSecretCredentialStore(secrets SecretClient) CredentialStore {
	return &secretCredentialStore{secrets: secrets}
}

func secretName(user string) string {
	return cositypes.CredentialSecretPrefix + user
}

func (s *secretCredentialStore) Get(ctx context.Context, user string) (*Credential, error) {
	secret, err := s.secrets.Get(ctx, secretName(user), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("credential for %q: %w", user, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("unable to read credential for %q: %w", user, err)
	}
	credential := &Credential{
		AccessKeyID:      string(secret.Data[cositypes.CredentialKeyAccessKey]),
		SecretKey:        string(secret.Data[cositypes.CredentialKeySecretKey]),
		GrantFingerprint: string(secret.Data[cositypes.CredentialKeyGrantFingerprint]),
	}
	if credential.AccessKeyID == "" || credential.SecretKey == "" || credential.GrantFingerprint == "" {
		// A half-written or pre-fingerprint Secret is as good as none. The caller
		// reconciles the backend user and mints a key with request metadata.
		return nil, fmt.Errorf("credential for %q is incomplete: %w", user, ErrNotFound)
	}
	return credential, nil
}

func (s *secretCredentialStore) Put(ctx context.Context, user string, credential Credential) error {
	desired := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:   secretName(user),
			Labels: map[string]string{"app.kubernetes.io/managed-by": "vsphere-cosi-driver"},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			cositypes.CredentialKeyAccessKey:        []byte(credential.AccessKeyID),
			cositypes.CredentialKeySecretKey:        []byte(credential.SecretKey),
			cositypes.CredentialKeyGrantFingerprint: []byte(credential.GrantFingerprint),
		},
	}

	_, err := s.secrets.Create(ctx, desired, metav1.CreateOptions{})
	if err == nil {
		return nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("unable to store credential for %q: %w", user, err)
	}

	existing, err := s.secrets.Get(ctx, desired.Name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("unable to read credential for %q: %w", user, err)
	}
	existing.Data = desired.Data
	if _, err := s.secrets.Update(ctx, existing, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("unable to update credential for %q: %w", user, err)
	}
	return nil
}

func (s *secretCredentialStore) Delete(ctx context.Context, user string) error {
	err := s.secrets.Delete(ctx, secretName(user), metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("unable to delete credential for %q: %w", user, err)
	}
	return nil
}

// IsNotFound reports whether err means "not found" for either kind of lookup.
func IsNotFound(err error) bool {
	return errors.Is(err, ErrNotFound)
}
