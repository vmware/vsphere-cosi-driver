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

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	cosi "sigs.k8s.io/container-object-storage-interface/proto"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/backend"
)

// DriverGenerateBucketId is phase 1. It only returns the ID and creates nothing, so a
// failure here can never leak a backend bucket. COSI passes "bc-" + BucketClaim UID,
// which is already unique and is the idempotency key.
func (s *ProvisionerServer) DriverGenerateBucketId(
	ctx context.Context,
	req *cosi.DriverGenerateBucketIdRequest) (
	*cosi.DriverGenerateBucketIdResponse, error) {

	if err := validateBucketClassParameters(req.GetParameters()); err != nil {
		return nil, err
	}
	if err := validateProtocols(req.GetProtocols()); err != nil {
		return nil, err
	}
	if err := validateManagedBucket(req.GetName()); err != nil {
		return nil, err
	}
	if err := s.authorizeBucket(ctx, req.GetName(), req.GetParameters()); err != nil {
		return nil, err
	}
	if _, err := s.backends.ForObjectStore(ctx, req.GetParameters()); err != nil {
		return nil, s.fail("select backend for bucket ID generation", err)
	}
	return &cosi.DriverGenerateBucketIdResponse{BucketId: req.GetName()}, nil
}

// DriverCreateBucket is phase 2. It succeeds when the bucket already exists.
func (s *ProvisionerServer) DriverCreateBucket(
	ctx context.Context,
	req *cosi.DriverCreateBucketRequest) (
	*cosi.DriverCreateBucketResponse, error) {

	bucket := req.GetBucketId()
	if err := validateManagedBucket(bucket); err != nil {
		return nil, err
	}
	if err := validateBucketClassParameters(req.GetParameters()); err != nil {
		return nil, err
	}
	if err := validateProtocols(req.GetProtocols()); err != nil {
		return nil, err
	}
	if err := s.authorizeBucket(ctx, bucket, req.GetParameters()); err != nil {
		return nil, err
	}

	unlock, err := s.locks.lockContext(ctx, "bucket/"+bucket)
	if err != nil {
		return nil, fail(err)
	}
	defer unlock()

	be, err := s.backends.ForObjectStore(ctx, req.GetParameters())
	if err != nil {
		return nil, s.fail("select backend for bucket creation", err)
	}
	if err := be.CreateBucket(ctx, bucket); err != nil {
		return nil, s.fail("create bucket", err)
	}
	s.log.Infow("bucket is ready", "bucket", bucket)
	return &cosi.DriverCreateBucketResponse{BucketInfo: bucketInfo(be, bucket)}, nil
}

// DriverGetBucket reports a statically provisioned COSI-owned bucket after the
// source and its prospective claim have been authorized.
func (s *ProvisionerServer) DriverGetBucket(
	ctx context.Context,
	req *cosi.DriverGetBucketRequest) (
	*cosi.DriverGetBucketResponse, error) {

	bucket := req.GetBucketId()
	if err := validateManagedBucket(bucket); err != nil {
		return nil, err
	}
	if err := validateExistingBucketParameters(req.GetParameters()); err != nil {
		return nil, err
	}
	if err := validateProtocols(req.GetProtocols()); err != nil {
		return nil, err
	}
	authorizer, ok := s.authorizer.(interface {
		AuthorizeStaticLookup(context.Context, string, map[string]string) error
	})
	if !ok {
		return nil, status.Error(codes.FailedPrecondition, "static bucket authorization is not configured")
	}
	if err := authorizer.AuthorizeStaticLookup(ctx, bucket, req.GetParameters()); err != nil {
		return nil, err
	}
	be, err := s.backends.ForObjectStore(ctx, req.GetParameters())
	if err != nil {
		return nil, s.fail("select backend for bucket lookup", err)
	}
	exists, err := be.BucketExists(ctx, bucket)
	if err != nil {
		return nil, s.fail("check bucket existence", err)
	}
	if !exists {
		return nil, status.Errorf(codes.NotFound, "bucket %q does not exist", bucket)
	}
	return &cosi.DriverGetBucketResponse{BucketInfo: bucketInfo(be, bucket)}, nil
}

// DriverDeleteBucket never deletes objects. A bucket that still holds objects is
// reported as a failed precondition, so data is never removed implicitly.
func (s *ProvisionerServer) DriverDeleteBucket(
	ctx context.Context,
	req *cosi.DriverDeleteBucketRequest) (
	*cosi.DriverDeleteBucketResponse, error) {

	bucket := req.GetBucketId()
	if err := validateManagedBucketCleanup(bucket); err != nil {
		return nil, err
	}
	if err := validateExistingBucketParameters(req.GetParameters()); err != nil {
		return nil, err
	}
	// Cleanup validates the managed bucket ID and store reference, but does not
	// re-authorize through ObjectStoreAccessPolicy. That policy may be gone or
	// narrowed while the bucket is being deleted.

	unlock, err := s.locks.lockContext(ctx, "bucket/"+bucket)
	if err != nil {
		return nil, fail(err)
	}
	defer unlock()

	authorizer, ok := s.authorizer.(interface {
		AuthorizeDelete(context.Context, string, map[string]string) (bool, error)
	})
	if !ok {
		return nil, status.Error(codes.FailedPrecondition, "bucket deletion authorization is not configured")
	}
	verifyMissing, err := authorizer.AuthorizeDelete(ctx, bucket, req.GetParameters())
	if err != nil {
		return nil, err
	}
	be, err := s.backends.ForObjectStore(ctx, req.GetParameters())
	if err != nil {
		return nil, s.fail("select backend for bucket deletion", err)
	}
	if verifyMissing {
		exists, err := be.BucketExists(ctx, bucket)
		if err != nil {
			return nil, s.fail("verify retained bucket is absent", err)
		}
		if exists {
			return nil, status.Error(codes.FailedPrecondition, "the previously adopted backend bucket still exists")
		}
		return &cosi.DriverDeleteBucketResponse{}, nil
	}

	err = be.DeleteBucket(ctx, bucket)
	switch {
	case err == nil, errors.Is(err, backend.ErrNotFound):
		s.log.Infow("bucket is deleted", "bucket", bucket)
		return &cosi.DriverDeleteBucketResponse{}, nil
	case errors.Is(err, backend.ErrBucketNotEmpty):
		return nil, status.Errorf(codes.FailedPrecondition,
			"bucket %q is not empty, and the driver never deletes objects: empty it first", bucket)
	default:
		return nil, s.fail("delete bucket", err)
	}
}
