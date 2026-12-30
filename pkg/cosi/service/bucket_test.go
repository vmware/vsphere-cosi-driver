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
	"fmt"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	cosi "sigs.k8s.io/container-object-storage-interface/proto"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/store"
)

type denyingBucketAuthorizer struct {
	message string
}

func (a denyingBucketAuthorizer) Authorize(context.Context, string, map[string]string) error {
	if a.message == "" {
		a.message = "bucket authorization denied"
	}
	return status.Error(codes.PermissionDenied, a.message)
}

func (a denyingBucketAuthorizer) AuthorizeDelete(context.Context, string, map[string]string) (bool, error) {
	return false, nil
}

// TestGenerateBucketID verifies phase-one validation and confirms that ID generation
// performs no backend mutation.
func TestGenerateBucketID(t *testing.T) {
	f := newFixture()
	response, err := f.srv.DriverGenerateBucketId(context.Background(),
		&cosi.DriverGenerateBucketIdRequest{Name: testBucket, Parameters: testBucketParameters()})
	if err != nil || response.GetBucketId() != testBucket {
		t.Fatalf("got %v, %v", response, err)
	}
	if len(f.be.calls) != 0 {
		t.Errorf("phase 1 must not touch the backend: %v", f.be.calls)
	}

	for _, name := range []string{"", "reports", "bc-UPPER", "bc-a..b", "bc-", "192.168.1.1", strings.Repeat("a", 64)} {
		_, err := f.srv.DriverGenerateBucketId(context.Background(), &cosi.DriverGenerateBucketIdRequest{Name: name})
		wantCode(t, err, codes.InvalidArgument)
	}
	_, err = f.srv.DriverGenerateBucketId(context.Background(), &cosi.DriverGenerateBucketIdRequest{
		Name: testBucket, Parameters: map[string]string{"encryption": "aes"}})
	wantCode(t, err, codes.InvalidArgument)
	f.prov.err = fmt.Errorf("secret: %w", store.ErrNotFound)
	_, err = f.srv.DriverGenerateBucketId(context.Background(), &cosi.DriverGenerateBucketIdRequest{
		Name: testBucket, Parameters: testBucketParameters()})
	wantCode(t, err, codes.Unavailable)
}

// TestCreateBucket verifies S3 bucket creation, idempotent retries, ownership
// conflicts, and transient credential failures.
func TestCreateBucket(t *testing.T) {
	f := newFixture()
	delete(f.be.buckets, testBucket)
	req := &cosi.DriverCreateBucketRequest{
		BucketId:   testBucket,
		Protocols:  []*cosi.ObjectProtocol{{Type: cosi.ObjectProtocol_S3}},
		Parameters: testBucketParameters(),
	}
	for range 2 { // the second call is a repeat and must also succeed
		response, err := f.srv.DriverCreateBucket(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		s3 := response.GetBucketInfo().GetS3()
		if s3.GetBucketName() != testBucket || s3.GetEndpoint() != "https://s3.example" ||
			s3.GetAddressingStyle().GetStyle() != cosi.S3AddressingStyle_PATH {
			t.Errorf("unexpected bucket info: %v", s3)
		}
	}

	f.be.taken[testBucket] = true
	_, err := f.srv.DriverCreateBucket(context.Background(), req)
	wantCode(t, err, codes.AlreadyExists)

	_, err = f.srv.DriverCreateBucket(context.Background(), &cosi.DriverCreateBucketRequest{BucketId: "static-bucket"})
	wantCode(t, err, codes.InvalidArgument)

	f.prov.err = fmt.Errorf("secret: %w", store.ErrNotFound)
	_, err = f.srv.DriverCreateBucket(context.Background(), req)
	wantCode(t, err, codes.Unavailable)
}

// TestGetBucket verifies that static lookup accepts any valid backend bucket name
// after the configured authorizer approves its COSI Bucket and namespace policy.
func TestGetBucket(t *testing.T) {
	f := newFixture()
	response, err := f.srv.DriverGetBucket(context.Background(), &cosi.DriverGetBucketRequest{
		BucketId: testBucket, Parameters: testAccessParameters(),
	})
	if err != nil || response.GetBucketInfo().GetS3().GetBucketName() != testBucket {
		t.Fatalf("got %v, %v", response, err)
	}
	// Static backend buckets may have been created outside COSI and have no bc- prefix.
	f.be.buckets["legacy-data"] = true
	if response, err := f.srv.DriverGetBucket(context.Background(), &cosi.DriverGetBucketRequest{
		BucketId: "legacy-data", Parameters: testAccessParameters(),
	}); err != nil || response.GetBucketInfo().GetS3().GetBucketName() != "legacy-data" {
		t.Fatalf("authorized external static bucket was rejected: %v, %v", response, err)
	}
	// A static bucket may use a COSI name after successful authorization.
	f.be.buckets["bc-static"] = true
	if _, err := f.srv.DriverGetBucket(context.Background(), &cosi.DriverGetBucketRequest{
		BucketId: "bc-static", Parameters: testAccessParameters(),
	}); err != nil {
		t.Fatalf("static bucket with a dynamic-looking name must be discoverable: %v", err)
	}
	_, err = f.srv.DriverGetBucket(context.Background(), &cosi.DriverGetBucketRequest{
		BucketId: "bc-no-such-bucket", Parameters: testAccessParameters(),
	})
	wantCode(t, err, codes.NotFound)
}

func TestGetBucketAllowsExistingReservedS3BucketNames(t *testing.T) {
	reservedNames := []string{
		"xn--bucket-name",
		"sthree-bucket-name",
		"amzn-s3-demo-bucket",
		"customer-data-s3alias",
		"customer-data--ol-s3",
		"customer-data.mrap",
		"customer-data--x-s3",
		"customer-data--table-s3",
	}

	for _, name := range reservedNames {
		t.Run(name, func(t *testing.T) {
			wantCode(t, validateBucketName(name), codes.InvalidArgument)
			f := newFixture()
			f.be.buckets[name] = true
			_, err := f.srv.DriverGetBucket(context.Background(), &cosi.DriverGetBucketRequest{
				BucketId: name, Parameters: testAccessParameters(),
			})
			if err != nil {
				t.Fatalf("valid existing bucket name %q was rejected: %v", name, err)
			}
		})
	}
}

func TestDeleteLegacyBucketWithReservedSuffix(t *testing.T) {
	f := newFixture()
	name := "bc-legacy--x-s3"
	f.be.buckets[name] = true
	_, err := f.srv.DriverDeleteBucket(context.Background(), &cosi.DriverDeleteBucketRequest{
		BucketId: name, Parameters: testAccessParameters(),
	})
	if err != nil || f.be.buckets[name] {
		t.Fatalf("legacy bucket cleanup: exists=%v, error=%v", f.be.buckets[name], err)
	}
}

func TestGetAndDeleteBucketAllowUnknownParameters(t *testing.T) {
	f := newFixture()
	parameters := testAccessParameters()
	parameters["quota"] = "100Gi"

	if _, err := f.srv.DriverGetBucket(context.Background(), &cosi.DriverGetBucketRequest{
		BucketId: testBucket, Parameters: parameters,
	}); err != nil {
		t.Fatalf("GetBucket rejected an unknown forward-compatible parameter: %v", err)
	}
	if _, err := f.srv.DriverDeleteBucket(context.Background(), &cosi.DriverDeleteBucketRequest{
		BucketId: testBucket, Parameters: parameters,
	}); err != nil {
		t.Fatalf("DeleteBucket rejected an unknown forward-compatible parameter: %v", err)
	}
}

// TestDeleteBucket verifies safe, repeatable deletion and protects non-empty or
// unowned buckets.
func TestDeleteBucket(t *testing.T) {
	f := newFixture()
	req := &cosi.DriverDeleteBucketRequest{BucketId: testBucket, Parameters: testAccessParameters()}

	f.be.nonEmpty[testBucket] = true
	_, err := f.srv.DriverDeleteBucket(context.Background(), req)
	wantCode(t, err, codes.FailedPrecondition)
	if !f.be.buckets[testBucket] {
		t.Fatal("a non-empty bucket must stay")
	}

	f.be.nonEmpty[testBucket] = false
	if _, err := f.srv.DriverDeleteBucket(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if _, err := f.srv.DriverDeleteBucket(context.Background(), req); err != nil {
		t.Fatalf("deleting a deleted bucket must succeed: %v", err)
	}

	// The service Secret is required even for delete, so a missing credential is
	// surfaced instead of silently treating the operation as complete.
	f.prov.err = fmt.Errorf("secret: %w", store.ErrNotFound)
	_, err = f.srv.DriverDeleteBucket(context.Background(), req)
	wantCode(t, err, codes.Unavailable)

	// An identifier alone never authorizes deletion of an external bucket.
	f.prov.err = nil
	f.srv.authorizer = denyDeleteBucketAuthorizer{}
	_, err = f.srv.DriverDeleteBucket(context.Background(), &cosi.DriverDeleteBucketRequest{
		BucketId: "legacy-data", Parameters: testAccessParameters(),
	})
	wantCode(t, err, codes.PermissionDenied)
}

type denyDeleteBucketAuthorizer struct{}

func (denyDeleteBucketAuthorizer) Authorize(context.Context, string, map[string]string) error {
	return nil
}

func (denyDeleteBucketAuthorizer) AuthorizeDelete(context.Context, string, map[string]string) (bool, error) {
	return false, status.Error(codes.PermissionDenied, "no COSI Bucket authorizes deletion")
}

// TestDeleteBucketDoesNotRequireBucketAuthorization verifies that cleanup still
// completes when the namespace ObjectStoreAccessPolicy is missing or no longer
// permits the ObjectStore. This is required because policy teardown can race
// with the COSI Bucket finalizer.
func TestDeleteBucketDoesNotRequireBucketAuthorization(t *testing.T) {
	f := newFixture()
	f.srv.authorizer = denyingBucketAuthorizer{message: "ObjectStoreAccessPolicy is missing or narrowed"}

	if _, err := f.srv.DriverDeleteBucket(context.Background(), &cosi.DriverDeleteBucketRequest{
		BucketId: testBucket, Parameters: testAccessParameters(),
	}); err != nil {
		t.Fatalf("delete must not depend on ObjectStoreAccessPolicy: %v", err)
	}
	if f.be.buckets[testBucket] {
		t.Fatal("bucket still exists after successful cleanup")
	}
	if got := f.be.count("DeleteBucket"); got != 1 {
		t.Fatalf("DeleteBucket calls = %d, want 1", got)
	}
}
