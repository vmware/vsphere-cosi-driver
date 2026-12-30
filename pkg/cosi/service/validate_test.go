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
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/backend"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/store"
)

// TestValidateS3Protocol verifies that an explicit protocol must be S3.
func TestValidateS3Protocol(t *testing.T) {
	if err := validateS3Protocol(&cosi.ObjectProtocol{Type: cosi.ObjectProtocol_S3}); err != nil {
		t.Fatalf("S3 protocol rejected: %v", err)
	}
	if code := status.Code(validateS3Protocol(nil)); code != codes.InvalidArgument {
		t.Fatalf("missing protocol code = %v, want %v", code, codes.InvalidArgument)
	}
}

func TestExistingBucketIdentifierSurvivesReservedNameRules(t *testing.T) {
	name := "bc-legacy--x-s3"
	if status.Code(validateBucketName(name)) != codes.InvalidArgument {
		t.Fatal("new bucket name must be rejected")
	}
	if err := validateManagedBucketCleanup(name); err != nil {
		t.Fatalf("legacy managed bucket cleanup rejected: %v", err)
	}
	if status.Code(validateManagedBucketCleanup("invalid_bucket")) != codes.InvalidArgument {
		t.Fatal("malformed bucket identifier must still be rejected during cleanup")
	}
	if _, err := revokedBucketIDs([]*cosi.DriverRevokeBucketAccessRequest_AccessedBucket{{BucketId: name}}); err != nil {
		t.Fatalf("legacy grant revoke rejected: %v", err)
	}
	if _, err := bucketAccesses([]*cosi.DriverGrantBucketAccessRequest_AccessRequestedBucket{
		accessRequestedBucket(name),
	}); err != nil {
		t.Fatalf("legacy grant retry rejected: %v", err)
	}
}

// TestValidateObjectStoreRef verifies that ObjectStore references are fully
// qualified and use valid Kubernetes namespace and name components.
func TestValidateObjectStoreRef(t *testing.T) {
	for _, test := range []struct {
		name string
		ref  string
		ok   bool
	}{
		{name: "valid", ref: "team-a/store-a", ok: true},
		{name: "missing namespace", ref: "/store-a"},
		{name: "missing name", ref: "team-a/"},
		{name: "too many parts", ref: "team-a/store-a/extra"},
		{name: "invalid namespace", ref: "team_a/store-a"},
		{name: "invalid name", ref: "team-a/Store_A"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := validateObjectStoreRef(test.ref)
			if test.ok && err != nil {
				t.Fatalf("valid ObjectStore reference rejected: %v", err)
			}
			if !test.ok && status.Code(err) != codes.InvalidArgument {
				t.Fatalf("invalid ObjectStore reference code = %v, want %v", status.Code(err), codes.InvalidArgument)
			}
		})
	}
}

// TestValidateParameters verifies which class parameters are accepted: the store
// reference, an optional vsan store type and an optional project.
func TestValidateParameters(t *testing.T) {
	store := "team-a/store-a"
	for _, test := range []struct {
		name       string
		parameters map[string]string
		ok         bool
	}{
		{name: "store only", parameters: map[string]string{"objectStore": store}, ok: true},
		{name: "vsan type", parameters: map[string]string{"objectStore": store, "objectStoreType": "vsan"}, ok: true},
		{name: "project", parameters: map[string]string{"objectStore": store, "project": "proj-a"}, ok: true},
		{name: "type and project", parameters: map[string]string{
			"objectStore": store, "objectStoreType": "vsan", "project": "proj-a"}, ok: true},
		{name: "project with spaces is trimmed", parameters: map[string]string{
			"objectStore": store, "project": " proj-a "}, ok: true},
		{name: "unknown type", parameters: map[string]string{"objectStore": store, "objectStoreType": "ceph"}},
		{name: "empty type", parameters: map[string]string{"objectStore": store, "objectStoreType": ""}},
		{name: "empty project", parameters: map[string]string{"objectStore": store, "project": ""}},
		{name: "blank project", parameters: map[string]string{"objectStore": store, "project": "  "}},
		{name: "project with a slash", parameters: map[string]string{"objectStore": store, "project": "a/b"}},
		{name: "project too long", parameters: map[string]string{
			"objectStore": store, "project": strings.Repeat("a", 64)}},
		{name: "unknown parameter", parameters: map[string]string{"objectStore": store, "quota": "100Gi"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := validateParameters(test.parameters)
			if test.ok && err != nil {
				t.Fatalf("valid parameters rejected: %v", err)
			}
			if !test.ok && status.Code(err) != codes.InvalidArgument {
				t.Fatalf("code = %v (%v), want %v", status.Code(err), err, codes.InvalidArgument)
			}
		})
	}
}

func TestValidateExistingBucketParametersAllowsUnknownParameters(t *testing.T) {
	parameters := map[string]string{
		"objectStore": "team-a/store-a",
		"quota":       "100Gi",
	}
	if err := validateExistingBucketParameters(parameters); err != nil {
		t.Fatalf("existing-resource parameters rejected a forward-compatible parameter: %v", err)
	}
}

func TestValidateExistingBucketParametersStillRequiresObjectStore(t *testing.T) {
	for name, parameters := range map[string]map[string]string{
		"missing": {"quota": "100Gi"},
		"invalid": {"objectStore": "team_a/store-a", "quota": "100Gi"},
	} {
		t.Run(name, func(t *testing.T) {
			if status.Code(validateExistingBucketParameters(parameters)) != codes.InvalidArgument {
				t.Fatalf("parameters = %v, code = %v, want %v", parameters,
					status.Code(validateExistingBucketParameters(parameters)), codes.InvalidArgument)
			}
		})
	}
}

// TestFailMapsBackendErrors verifies that backend failures are translated to
// stable COSI status codes while preserving errors that are already statuses.
func TestFailMapsBackendErrors(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		code codes.Code
	}{
		{name: "status preserved", err: status.Error(codes.Aborted, "already classified"), code: codes.Aborted},
		{name: "canceled", err: context.Canceled, code: codes.Canceled},
		{name: "deadline", err: context.DeadlineExceeded, code: codes.DeadlineExceeded},
		{name: "credential missing", err: store.ErrNotFound, code: codes.Unavailable},
		{name: "credential not ready", err: store.ErrNotReady, code: codes.Unavailable},
		{name: "limit", err: backend.ErrLimitExceeded, code: codes.ResourceExhausted},
		{name: "access denied", err: backend.ErrAccessDenied, code: codes.PermissionDenied},
		{name: "bucket taken", err: backend.ErrBucketTaken, code: codes.AlreadyExists},
		{name: "not found", err: backend.ErrNotFound, code: codes.NotFound},
		{name: "not empty", err: backend.ErrBucketNotEmpty, code: codes.FailedPrecondition},
		{name: "object store rejected request", err: backend.ErrInvalidRequest, code: codes.Unavailable},
		{name: "object store conflict", err: backend.ErrConflict, code: codes.Unavailable},
		{name: "unknown", err: fmt.Errorf("unknown backend failure"), code: codes.Unavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := status.Code(fail(test.err)); got != test.code {
				t.Fatalf("fail(%v) code = %v, want %v", test.err, got, test.code)
			}
		})
	}
}
