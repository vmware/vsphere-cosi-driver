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

package vks

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/rest"
	cosiv1alpha2 "sigs.k8s.io/container-object-storage-interface/client/apis/objectstorage/v1alpha2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/vks/config"
)

// SupervisorClient is the part of the Supervisor API the provisioner uses. It
// is scoped to the Supervisor namespace that hosts the cluster. Its methods
// return the errors of the Kubernetes API, so callers test them with the
// apierrors helpers.
type SupervisorClient interface {
	GetBucketClaim(ctx context.Context, name string) (*cosiv1alpha2.BucketClaim, error)
	CreateBucketClaim(ctx context.Context, claim *cosiv1alpha2.BucketClaim) error
	DeleteBucketClaim(ctx context.Context, name string) error
	GetBucket(ctx context.Context, name string) (*cosiv1alpha2.Bucket, error)
	GetBucketAccess(ctx context.Context, name string) (*cosiv1alpha2.BucketAccess, error)
	CreateBucketAccess(ctx context.Context, access *cosiv1alpha2.BucketAccess) error
	DeleteBucketAccess(ctx context.Context, name string) error
	GetSecret(ctx context.Context, name string) (*corev1.Secret, error)
}

// GuestClient is the part of the guest cluster's API the provisioner uses.
type GuestClient interface {
	GetBucket(ctx context.Context, name string) (*cosiv1alpha2.Bucket, error)
	GetBucketClaim(ctx context.Context, namespace, name string) (*cosiv1alpha2.BucketClaim, error)
	FindBucketAccess(ctx context.Context, uid types.UID) (*cosiv1alpha2.BucketAccess, error)
}

// Scheme returns a scheme that knows the COSI types and Secrets.
func Scheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	utilruntime.Must(corev1.AddToScheme(scheme))
	utilruntime.Must(cosiv1alpha2.AddToScheme(scheme))
	return scheme
}

// NewSupervisorClient returns a SupervisorClient for the Supervisor that cfg points at.
func NewSupervisorClient(cfg *config.Config) (SupervisorClient, error) {
	c, err := client.New(cfg.Rest, client.Options{Scheme: Scheme()})
	if err != nil {
		return nil, fmt.Errorf("unable to create the Supervisor client: %w", err)
	}
	return ctrlSupervisor{c: c, namespace: cfg.Cluster.Namespace}, nil
}

// NewGuestClient returns a GuestClient that reads through c.
func NewGuestClient(c client.Client) GuestClient {
	return ctrlGuest{c: c}
}

// NewInClusterGuestClient returns a GuestClient for the cluster the process runs
// in, with the credentials of its service account.
func NewInClusterGuestClient() (GuestClient, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("unable to load the in-cluster configuration: %w", err)
	}
	c, err := client.New(cfg, client.Options{Scheme: Scheme()})
	if err != nil {
		return nil, fmt.Errorf("unable to create the guest client: %w", err)
	}
	return ctrlGuest{c: c}, nil
}

type ctrlSupervisor struct {
	c         client.Client
	namespace string
}

func (s ctrlSupervisor) GetBucketClaim(ctx context.Context, name string) (*cosiv1alpha2.BucketClaim, error) {
	claim := &cosiv1alpha2.BucketClaim{}
	if err := s.c.Get(ctx, client.ObjectKey{Namespace: s.namespace, Name: name}, claim); err != nil {
		return nil, err
	}
	return claim, nil
}

func (s ctrlSupervisor) CreateBucketClaim(ctx context.Context, claim *cosiv1alpha2.BucketClaim) error {
	if claim.Namespace != s.namespace {
		return fmt.Errorf("claim namespace %q is not the hosting namespace %q", claim.Namespace, s.namespace)
	}
	return s.c.Create(ctx, claim)
}

func (s ctrlSupervisor) DeleteBucketClaim(ctx context.Context, name string) error {
	return s.c.Delete(ctx, &cosiv1alpha2.BucketClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: s.namespace, Name: name},
	})
}

// GetBucket reads a Supervisor Bucket, which is cluster-scoped. The S3
// information is published on the Bucket status and not on the claim.
func (s ctrlSupervisor) GetBucket(ctx context.Context, name string) (*cosiv1alpha2.Bucket, error) {
	bucket := &cosiv1alpha2.Bucket{}
	if err := s.c.Get(ctx, client.ObjectKey{Name: name}, bucket); err != nil {
		return nil, err
	}
	return bucket, nil
}

func (s ctrlSupervisor) GetBucketAccess(ctx context.Context, name string) (*cosiv1alpha2.BucketAccess, error) {
	access := &cosiv1alpha2.BucketAccess{}
	if err := s.c.Get(ctx, client.ObjectKey{Namespace: s.namespace, Name: name}, access); err != nil {
		return nil, err
	}
	return access, nil
}

func (s ctrlSupervisor) CreateBucketAccess(ctx context.Context, access *cosiv1alpha2.BucketAccess) error {
	if access.Namespace != s.namespace {
		return fmt.Errorf("access namespace %q is not the hosting namespace %q", access.Namespace, s.namespace)
	}
	return s.c.Create(ctx, access)
}

func (s ctrlSupervisor) DeleteBucketAccess(ctx context.Context, name string) error {
	return s.c.Delete(ctx, &cosiv1alpha2.BucketAccess{
		ObjectMeta: metav1.ObjectMeta{Namespace: s.namespace, Name: name},
	})
}

func (s ctrlSupervisor) GetSecret(ctx context.Context, name string) (*corev1.Secret, error) {
	secret := &corev1.Secret{}
	if err := s.c.Get(ctx, client.ObjectKey{Namespace: s.namespace, Name: name}, secret); err != nil {
		return nil, err
	}
	return secret, nil
}

type ctrlGuest struct {
	c client.Client
}

func (g ctrlGuest) GetBucket(ctx context.Context, name string) (*cosiv1alpha2.Bucket, error) {
	bucket := &cosiv1alpha2.Bucket{}
	if err := g.c.Get(ctx, client.ObjectKey{Name: name}, bucket); err != nil {
		return nil, err
	}
	return bucket, nil
}

func (g ctrlGuest) GetBucketClaim(ctx context.Context, namespace, name string) (*cosiv1alpha2.BucketClaim, error) {
	claim := &cosiv1alpha2.BucketClaim{}
	if err := g.c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, claim); err != nil {
		return nil, err
	}
	return claim, nil
}

// FindBucketAccess lists the BucketAccesses of the cluster and returns the one
// with the given UID, because the access RPCs carry the UID but not the
// namespace or name.
func (g ctrlGuest) FindBucketAccess(ctx context.Context, uid types.UID) (*cosiv1alpha2.BucketAccess, error) {
	list := &cosiv1alpha2.BucketAccessList{}
	if err := g.c.List(ctx, list); err != nil {
		return nil, err
	}
	for i := range list.Items {
		if list.Items[i].UID == uid {
			return &list.Items[i], nil
		}
	}
	return nil, apierrors.NewNotFound(cosiv1alpha2.GroupVersion.WithResource("bucketaccesses").GroupResource(), string(uid))
}
