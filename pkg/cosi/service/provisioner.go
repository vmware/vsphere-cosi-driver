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

package service

import (
	"context"
	"errors"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	cosi "sigs.k8s.io/container-object-storage-interface/proto"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/backend"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/store"
	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
)

// ProvisionerServer implements the COSI Provisioner service on an object store. It acts as
// svc-cosi, the account root user of the ObjectStore: it creates buckets, and one
// backend user per BucketAccess.
type ProvisionerServer struct {
	cosi.UnimplementedProvisionerServer

	log        *zap.SugaredLogger
	backends   backend.Provider
	creds      store.CredentialStore
	locks      keyedMutex
	authorizer BucketClaimAuthorizer

	probeTimeout  time.Duration
	probeInterval time.Duration
}

// Option configures a ProvisionerServer.
type Option func(*ProvisionerServer)

// WithProbeTimeout sets how long a grant waits for the object store to accept a new key.
func WithProbeTimeout(timeout time.Duration) Option {
	return func(s *ProvisionerServer) { s.probeTimeout = timeout }
}

// WithProbeInterval sets the pause between probe attempts.
func WithProbeInterval(interval time.Duration) Option {
	return func(s *ProvisionerServer) { s.probeInterval = interval }
}

// WithBucketClaimAuthorizer enables BucketClass namespace authorization.
func WithBucketClaimAuthorizer(authorizer BucketClaimAuthorizer) Option {
	return func(s *ProvisionerServer) { s.authorizer = authorizer }
}

func (s *ProvisionerServer) authorizeBucket(
	ctx context.Context, bucketID string, parameters map[string]string) error {
	if s.authorizer == nil {
		return nil
	}
	return s.authorizer.Authorize(ctx, bucketID, parameters)
}

func NewProvisionerServer(
	log *zap.SugaredLogger,
	backends backend.Provider,
	creds store.CredentialStore,
	options ...Option) *ProvisionerServer {

	s := &ProvisionerServer{
		log:           log,
		backends:      backends,
		creds:         creds,
		probeTimeout:  cositypes.DefaultProbeTimeout,
		probeInterval: time.Second,
	}
	for _, option := range options {
		option(s)
	}
	return s
}

func bucketInfo(be backend.ObjectStoreBackend, bucket string) *cosi.BucketInfo {
	return &cosi.BucketInfo{S3: &cosi.S3BucketInfo{
		BucketName: bucket,
		Endpoint:   be.S3Endpoint(),
		Region:     be.Region(),
		// One object store serves one DNS name and one certificate.
		AddressingStyle: &cosi.S3AddressingStyle{Style: cosi.S3AddressingStyle_PATH},
	}}
}

// fail maps an error to a gRPC status. Anything unrecognized is Unavailable, so COSI
// retries it.
func fail(err error) error {
	if _, ok := status.FromError(err); ok {
		return err
	}
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return status.FromContextError(err).Err()
	case errors.Is(err, store.ErrNotFound):
		return status.Errorf(codes.Unavailable, "the ObjectStore has no svc-cosi credential yet: %v", err)
	case errors.Is(err, store.ErrNotReady):
		return status.Errorf(codes.Unavailable, "%v", err)
	case errors.Is(err, backend.ErrLimitExceeded):
		return status.Errorf(codes.ResourceExhausted, "%v", err)
	case errors.Is(err, backend.ErrAccessDenied):
		return status.Errorf(codes.PermissionDenied, "svc-cosi is not allowed to do this: %v", err)
	case errors.Is(err, backend.ErrBucketTaken):
		return status.Errorf(codes.AlreadyExists, "%v", err)
	case errors.Is(err, backend.ErrNotFound):
		return status.Errorf(codes.NotFound, "%v", err)
	case errors.Is(err, backend.ErrBucketNotEmpty):
		return status.Errorf(codes.FailedPrecondition, "%v", err)
	case errors.Is(err, backend.ErrInvalidRequest):
		return status.Error(codes.Unavailable, "the object store rejected a driver request")
	case errors.Is(err, backend.ErrConflict):
		return status.Error(codes.Unavailable, "the object store reported a conflicting state")
	default:
		return status.Errorf(codes.Unavailable, "%v", err)
	}
}

func (s *ProvisionerServer) fail(operation string, err error) error {
	if errors.Is(err, backend.ErrInvalidRequest) || errors.Is(err, backend.ErrConflict) {
		s.log.Errorw("object store rejected a driver request", "operation", operation, "error", err)
	}
	return fail(err)
}
