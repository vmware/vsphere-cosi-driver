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

// Package store reads the svc-cosi credential and keeps the driver's credential store.
package store

import (
	"context"
	"errors"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var (
	// ErrNotFound means the requested Secret does not exist, or the operator has not
	// written the per-ObjectStore svc-cosi Secret yet.
	ErrNotFound = errors.New("not found")

	// ErrNotReady means the svc-cosi Secret exists but is incomplete. Retry later.
	ErrNotReady = errors.New("service credential is incomplete")
)

// SecretClient is the part of a namespaced Secrets client the driver uses.
// client-go's SecretInterface satisfies it.
type SecretClient interface {
	Get(ctx context.Context, name string, opts metav1.GetOptions) (*corev1.Secret, error)
	Create(ctx context.Context, secret *corev1.Secret, opts metav1.CreateOptions) (*corev1.Secret, error)
	Update(ctx context.Context, secret *corev1.Secret, opts metav1.UpdateOptions) (*corev1.Secret, error)
	Delete(ctx context.Context, name string, opts metav1.DeleteOptions) error
}

// ServiceConfig is what the driver needs to act as svc-cosi, the account root user
// of one ObjectStore.
type ServiceConfig struct {
	AccessKey   string
	SecretKey   string
	IAMEndpoint string
	S3Endpoint  string
	Region      string
	// CA is an optional PEM bundle. Empty means the system roots.
	CA []byte
}

// ServiceResolver finds the per-ObjectStore svc-cosi credential for a request. The
// resolver derives the Secret name from the objectStore class parameter.
type ServiceResolver interface {
	Resolve(ctx context.Context, parameters map[string]string) (*ServiceConfig, error)
}
