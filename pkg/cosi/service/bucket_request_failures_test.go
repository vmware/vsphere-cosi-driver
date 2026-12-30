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
	"testing"

	"google.golang.org/grpc/codes"

	cosi "sigs.k8s.io/container-object-storage-interface/proto"
)

// TestGenerateBucketIDRejectsUnusableRequests covers requests that phase one refuses before
// any backend call.
func TestGenerateBucketIDRejectsUnusableRequests(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  *cosi.DriverGenerateBucketIdRequest
	}{
		{name: "azure protocol", req: &cosi.DriverGenerateBucketIdRequest{
			Name:       testBucket,
			Parameters: testBucketParameters(),
			Protocols:  []*cosi.ObjectProtocol{{Type: cosi.ObjectProtocol_AZURE}},
		}},
		{name: "name outside the driver prefix", req: &cosi.DriverGenerateBucketIdRequest{
			Name:       "legacy-data",
			Parameters: testBucketParameters(),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture()
			_, err := f.srv.DriverGenerateBucketId(context.Background(), tc.req)
			wantCode(t, err, codes.InvalidArgument)
			if len(f.be.calls) != 0 {
				t.Errorf("rejected request reached the backend: %v", f.be.calls)
			}
		})
	}
}

// TestGenerateBucketIDRequiresAuthorization checks that phase one is refused when the
// BucketClaim namespace does not allow the bucket.
func TestGenerateBucketIDRequiresAuthorization(t *testing.T) {
	f := newFixture()
	f.srv.authorizer = denyingBucketAuthorizer{}
	_, err := f.srv.DriverGenerateBucketId(context.Background(),
		&cosi.DriverGenerateBucketIdRequest{Name: testBucket, Parameters: testBucketParameters()})
	wantCode(t, err, codes.PermissionDenied)
	if len(f.be.calls) != 0 {
		t.Errorf("unauthorized request reached the backend: %v", f.be.calls)
	}
}

// TestCreateBucketRejectsUnusableRequests covers requests that phase two refuses before it
// creates anything.
func TestCreateBucketRejectsUnusableRequests(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(req *cosi.DriverCreateBucketRequest)
	}{
		{name: "invalid bucket name", mutate: func(req *cosi.DriverCreateBucketRequest) {
			req.BucketId = "bc-UPPER"
		}},
		{name: "no ObjectStore parameter", mutate: func(req *cosi.DriverCreateBucketRequest) {
			req.Parameters = nil
		}},
		{name: "ObjectStore reference without a namespace", mutate: func(req *cosi.DriverCreateBucketRequest) {
			req.Parameters = map[string]string{"objectStore": "store-a"}
		}},
		{name: "azure protocol", mutate: func(req *cosi.DriverCreateBucketRequest) {
			req.Protocols = []*cosi.ObjectProtocol{{Type: cosi.ObjectProtocol_AZURE}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture()
			delete(f.be.buckets, testBucket)
			req := &cosi.DriverCreateBucketRequest{
				BucketId:   testBucket,
				Protocols:  []*cosi.ObjectProtocol{{Type: cosi.ObjectProtocol_S3}},
				Parameters: testBucketParameters(),
			}
			tc.mutate(req)
			_, err := f.srv.DriverCreateBucket(context.Background(), req)
			wantCode(t, err, codes.InvalidArgument)
			if len(f.be.calls) != 0 {
				t.Errorf("rejected request reached the backend: %v", f.be.calls)
			}
		})
	}
}

// TestCreateBucketRequiresAuthorization checks that a bucket is not created when the
// BucketClaim namespace does not allow it.
func TestCreateBucketRequiresAuthorization(t *testing.T) {
	f := newFixture()
	delete(f.be.buckets, testBucket)
	f.srv.authorizer = denyingBucketAuthorizer{}
	_, err := f.srv.DriverCreateBucket(context.Background(), &cosi.DriverCreateBucketRequest{
		BucketId:   testBucket,
		Protocols:  []*cosi.ObjectProtocol{{Type: cosi.ObjectProtocol_S3}},
		Parameters: testBucketParameters(),
	})
	wantCode(t, err, codes.PermissionDenied)
	if len(f.be.calls) != 0 {
		t.Errorf("unauthorized request reached the backend: %v", f.be.calls)
	}
}

// TestCreateBucketWithCanceledContextCreatesNothing checks that a request canceled before
// it gets the bucket lock never reaches the backend.
func TestCreateBucketWithCanceledContextCreatesNothing(t *testing.T) {
	f := newFixture()
	delete(f.be.buckets, testBucket)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := f.srv.DriverCreateBucket(ctx, &cosi.DriverCreateBucketRequest{
		BucketId:   testBucket,
		Protocols:  []*cosi.ObjectProtocol{{Type: cosi.ObjectProtocol_S3}},
		Parameters: testBucketParameters(),
	})
	wantCode(t, err, codes.Canceled)
	if len(f.be.calls) != 0 {
		t.Errorf("canceled request reached the backend: %v", f.be.calls)
	}
}

// TestGetBucketRejectsUnusableRequests covers the checks and backend failures of a static
// bucket lookup. A lookup is read-only, so it is never allowed to change the backend.
func TestGetBucketRejectsUnusableRequests(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(req *cosi.DriverGetBucketRequest)
		setup  func(ff *faultFixture)
		want   codes.Code
	}{
		{name: "invalid bucket name", want: codes.InvalidArgument, mutate: func(req *cosi.DriverGetBucketRequest) {
			req.BucketId = "bad_name"
		}},
		{name: "no ObjectStore parameter", want: codes.InvalidArgument, mutate: func(req *cosi.DriverGetBucketRequest) {
			req.Parameters = map[string]string{}
		}},
		{name: "azure protocol", want: codes.InvalidArgument, mutate: func(req *cosi.DriverGetBucketRequest) {
			req.Protocols = []*cosi.ObjectProtocol{{Type: cosi.ObjectProtocol_AZURE}}
		}},
		{name: "ObjectStore unavailable", want: codes.Unavailable, setup: func(ff *faultFixture) {
			ff.prov.err = errInjected
		}},
		{name: "existence check fails", want: codes.Unavailable, setup: func(ff *faultFixture) {
			ff.fb.faults["BucketExists"] = errInjected
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff := newFaultFixture()
			req := &cosi.DriverGetBucketRequest{BucketId: testBucket, Parameters: testAccessParameters()}
			if tc.mutate != nil {
				tc.mutate(req)
			}
			if tc.setup != nil {
				tc.setup(ff)
			}
			_, err := ff.srv.DriverGetBucket(context.Background(), req)
			wantCode(t, err, tc.want)
		})
	}
}

// TestDeleteBucketRejectsMissingObjectStore checks that a delete without an ObjectStore
// reference is refused, because the driver cannot choose the backend.
func TestDeleteBucketRejectsMissingObjectStore(t *testing.T) {
	f := newFixture()
	_, err := f.srv.DriverDeleteBucket(context.Background(), &cosi.DriverDeleteBucketRequest{
		BucketId: testBucket, Parameters: map[string]string{},
	})
	wantCode(t, err, codes.InvalidArgument)
	if len(f.be.calls) != 0 {
		t.Errorf("rejected delete reached the backend: %v", f.be.calls)
	}
}

// TestDeleteBucketWithCanceledContextKeepsTheBucket checks that a canceled delete never
// reaches the backend.
func TestDeleteBucketWithCanceledContextKeepsTheBucket(t *testing.T) {
	f := newFixture()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := f.srv.DriverDeleteBucket(ctx, &cosi.DriverDeleteBucketRequest{
		BucketId: testBucket, Parameters: testAccessParameters(),
	})
	wantCode(t, err, codes.Canceled)
	if !f.be.buckets[testBucket] {
		t.Fatal("a canceled delete removed the bucket")
	}
}

// TestDeleteBucketKeepsTheBucketWhenBackendFails checks that a failed delete is retryable
// and leaves the bucket in place.
func TestDeleteBucketKeepsTheBucketWhenBackendFails(t *testing.T) {
	ff := newFaultFixture()
	ff.fb.faults["DeleteBucket"] = errInjected
	_, err := ff.srv.DriverDeleteBucket(context.Background(), &cosi.DriverDeleteBucketRequest{
		BucketId: testBucket, Parameters: testAccessParameters(),
	})
	wantCode(t, err, codes.Unavailable)
	if !ff.be.buckets[testBucket] {
		t.Fatal("a failed delete removed the bucket")
	}
}
