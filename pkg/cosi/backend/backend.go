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

// Package backend talks to one object store as svc-cosi.
package backend

import (
	"context"
	"errors"

	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/store"
)

// Errors returned by an ObjectStoreBackend. Anything else is treated as retryable.
var (
	ErrNotFound      = errors.New("not found")
	ErrAlreadyExists = errors.New("already exists")
	// ErrInvalidDocument means the object store returned a policy document that is
	// empty or cannot be decoded. Callers treat it as "differs" and rewrite the policy.
	ErrInvalidDocument = errors.New("unreadable policy document")
	ErrLimitExceeded   = errors.New("limit exceeded")
	ErrBucketNotEmpty  = errors.New("bucket is not empty")
	// ErrBucketTaken means the bucket name belongs to another account.
	ErrBucketTaken = errors.New("bucket name is taken")
	// ErrAccessDenied means the credential is known but the action is not allowed.
	ErrAccessDenied = errors.New("access denied")
	// ErrBadCredentials means the object store does not recognize the key or signature.
	ErrBadCredentials = errors.New("credentials not accepted")
	// ErrInvalidRequest means the object store rejected a request or document that
	// the driver generated. It is retryable because the store configuration or
	// accepted contract may change independently of driver input validation.
	ErrInvalidRequest = errors.New("object-store request rejected")
	// ErrConflict means the object store rejected a state transition that may
	// succeed after a concurrent cleanup operation completes.
	ErrConflict = errors.New("object-store conflict")
)

// BucketOptions are the bucket features requested at creation.
type BucketOptions struct {
	// Versioning enables S3 versioning right after the bucket is created.
	Versioning bool
	// ObjectLock creates the bucket with Object Lock enabled. It can only be set at
	// creation and never disabled.
	ObjectLock bool
}

// ObjectStoreBackend is one object store, seen as its account root user.
type ObjectStoreBackend interface {
	S3Endpoint() string
	Region() string

	// CreateBucket succeeds when the account already owns the bucket. Versioning is
	// applied to an existing bucket too, so a retry after a partial create converges.
	// Object Lock is not: it is only set when this call creates the bucket.
	CreateBucket(ctx context.Context, bucket string, opts BucketOptions) error
	// DeleteBucket never removes objects. It fails with ErrBucketNotEmpty instead.
	DeleteBucket(ctx context.Context, bucket string) error
	BucketExists(ctx context.Context, bucket string) (bool, error)

	CreateUser(ctx context.Context, user string) error
	DeleteUser(ctx context.Context, user string) error
	GetUserPolicy(ctx context.Context, user, policyName string) (string, error)
	PutUserPolicy(ctx context.Context, user, policyName, document string) error
	DeleteUserPolicy(ctx context.Context, user, policyName string) error
	ListAccessKeys(ctx context.Context, user string) ([]string, error)
	CreateAccessKey(ctx context.Context, user string) (store.Credential, error)
	DeleteAccessKey(ctx context.Context, user, accessKeyID string) error

	// Probe lists one object of the bucket with the given key. It returns nil when
	// the key works, ErrAccessDenied when the key is known but may not list, and
	// ErrBadCredentials when the object store does not know the key yet.
	Probe(ctx context.Context, credential store.Credential, bucket string) error
}

// Provider returns the ObjectStoreBackend for a request. It returns an error wrapping
// store.ErrNotFound when the selected ObjectStore has no svc-cosi credential,
// and one wrapping store.ErrNotReady while that credential is incomplete.
type Provider interface {
	ForObjectStore(ctx context.Context, parameters map[string]string) (ObjectStoreBackend, error)
}
