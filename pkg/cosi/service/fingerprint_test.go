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
	"crypto/sha256"
	"encoding/hex"
	"reflect"
	"testing"

	cosi "sigs.k8s.io/container-object-storage-interface/proto"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/policy"
)

// TestGrantFingerprintCanonicalizesEquivalentRequests verifies that retries
// produce the same fingerprint despite map and bucket ordering.
func TestGrantFingerprintCanonicalizesEquivalentRequests(t *testing.T) {
	req := grantRequest()
	req.Parameters = map[string]string{
		"objectStore": "team-a/store-a",
		"region":      "us-east-1",
	}
	accesses := []policy.BucketAccess{
		{
			Bucket:         testBucket2,
			ObjectData:     policy.ReadOnly,
			ObjectMetadata: policy.WriteOnly,
			BucketMetadata: policy.ReadWrite,
		},
		{
			Bucket:         testBucket,
			ObjectData:     policy.ReadWrite,
			ObjectMetadata: policy.ReadOnly,
			BucketMetadata: policy.WriteOnly,
		},
	}

	reordered := grantRequest()
	reordered.Parameters = map[string]string{
		"region":      "us-east-1",
		"objectStore": "team-a/store-a",
	}
	if got, want := grantFingerprint(reordered, []policy.BucketAccess{accesses[1], accesses[0]}), grantFingerprint(req, accesses); got != want {
		t.Fatalf("equivalent grants have different fingerprints: got %q, want %q", got, want)
	}
}

// TestGrantFingerprintDoesNotMutateInputs verifies that canonicalization sorts
// private copies rather than changing the request or access order supplied by
// the caller.
func TestGrantFingerprintDoesNotMutateInputs(t *testing.T) {
	req := grantRequest()
	req.Parameters = map[string]string{
		"z":           "last",
		"objectStore": "team-a/store-a",
		"a":           "first",
	}
	accesses := []policy.BucketAccess{
		{Bucket: testBucket2, ObjectData: policy.WriteOnly},
		{Bucket: testBucket, ObjectData: policy.ReadOnly},
	}
	parametersBefore := map[string]string{}
	for key, value := range req.Parameters {
		parametersBefore[key] = value
	}
	accessesBefore := append([]policy.BucketAccess(nil), accesses...)

	grantFingerprint(req, accesses)

	if !reflect.DeepEqual(req.Parameters, parametersBefore) {
		t.Fatalf("fingerprint changed request parameters: got %v, want %v", req.Parameters, parametersBefore)
	}
	if !reflect.DeepEqual(accesses, accessesBefore) {
		t.Fatalf("fingerprint changed access order: got %v, want %v", accesses, accessesBefore)
	}
}

// TestGrantFingerprintIsSHA256Hex verifies that the fingerprint has the
// documented fixed-size, hexadecimal representation of a SHA-256 digest.
func TestGrantFingerprintIsSHA256Hex(t *testing.T) {
	fingerprint := grantFingerprint(grantRequest(), []policy.BucketAccess{{Bucket: testBucket}})
	if len(fingerprint) != sha256.Size*2 {
		t.Fatalf("fingerprint length = %d, want %d", len(fingerprint), sha256.Size*2)
	}
	if _, err := hex.DecodeString(fingerprint); err != nil {
		t.Fatalf("fingerprint is not hexadecimal: %v", err)
	}
}

// TestGrantFingerprintChangesWithRequestFields verifies that every mutable
// request identity field changes the fingerprint used for idempotent retries.
func TestGrantFingerprintChangesWithRequestFields(t *testing.T) {
	base := grantRequest()
	baseFingerprint := grantFingerprint(base, []policy.BucketAccess{{Bucket: testBucket}})

	missingProtocol := grantRequest()
	missingProtocol.Protocol = nil
	unknownProtocol := grantRequest()
	unknownProtocol.Protocol.Type = cosi.ObjectProtocol_UNKNOWN
	missingAuthentication := grantRequest()
	missingAuthentication.AuthenticationType = nil
	unknownAuthentication := grantRequest()
	unknownAuthentication.AuthenticationType.Type = cosi.AuthenticationType_UNKNOWN
	serviceAccount := grantRequest()
	serviceAccount.ServiceAccountName = "svc-cosi"
	objectStore := grantRequest()
	objectStore.Parameters["objectStore"] = "team-a/store-b"

	for _, test := range []struct {
		name string
		got  string
	}{
		{name: "protocol presence", got: grantFingerprint(missingProtocol, []policy.BucketAccess{{Bucket: testBucket}})},
		{name: "protocol type", got: grantFingerprint(unknownProtocol, []policy.BucketAccess{{Bucket: testBucket}})},
		{name: "authentication presence", got: grantFingerprint(missingAuthentication, []policy.BucketAccess{{Bucket: testBucket}})},
		{name: "authentication type", got: grantFingerprint(unknownAuthentication, []policy.BucketAccess{{Bucket: testBucket}})},
		{name: "service account name", got: grantFingerprint(serviceAccount, []policy.BucketAccess{{Bucket: testBucket}})},
		{name: "object store parameter", got: grantFingerprint(objectStore, []policy.BucketAccess{{Bucket: testBucket}})},
		{name: "bucket name", got: grantFingerprint(grantRequest(), []policy.BucketAccess{{Bucket: testBucket2}})},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.got == baseFingerprint {
				t.Fatalf("changed %s has the same fingerprint: %q", test.name, test.got)
			}
		})
	}
}

// TestGrantFingerprintEncodesAllAccessModes verifies that each access category
// distinguishes None, read-only, write-only, and read-write permissions.
func TestGrantFingerprintEncodesAllAccessModes(t *testing.T) {
	modes := []policy.Mode{policy.None, policy.ReadOnly, policy.WriteOnly, policy.ReadWrite}
	categories := []struct {
		name string
		set  func(*policy.BucketAccess, policy.Mode)
	}{
		{name: "object data", set: func(access *policy.BucketAccess, mode policy.Mode) { access.ObjectData = mode }},
		{name: "object metadata", set: func(access *policy.BucketAccess, mode policy.Mode) { access.ObjectMetadata = mode }},
		{name: "bucket metadata", set: func(access *policy.BucketAccess, mode policy.Mode) { access.BucketMetadata = mode }},
	}

	for _, category := range categories {
		t.Run(category.name, func(t *testing.T) {
			fingerprints := make(map[string]policy.Mode, len(modes))
			for _, mode := range modes {
				access := policy.BucketAccess{Bucket: testBucket}
				category.set(&access, mode)
				fingerprint := grantFingerprint(grantRequest(), []policy.BucketAccess{access})
				if previous, exists := fingerprints[fingerprint]; exists {
					t.Fatalf("modes %v and %v have the same fingerprint: %q", previous, mode, fingerprint)
				}
				fingerprints[fingerprint] = mode
			}
		})
	}
}

// TestGrantFingerprintChangesWithAccess verifies that changing an S3 grant's
// permissions changes the identity used for idempotent retries.
func TestGrantFingerprintChangesWithAccess(t *testing.T) {
	req := grantRequest()
	accesses := []policy.BucketAccess{{Bucket: testBucket, ObjectData: policy.ReadOnly}}
	changed := []policy.BucketAccess{{Bucket: testBucket, ObjectData: policy.WriteOnly}}

	if got, want := grantFingerprint(req, changed), grantFingerprint(req, accesses); got == want {
		t.Fatalf("different S3 grants have the same fingerprint: %q", got)
	}
}
