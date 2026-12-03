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
	"testing"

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
		{Bucket: testBucket2, ObjectData: policy.ReadOnly},
		{Bucket: testBucket, ObjectData: policy.ReadWrite},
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
