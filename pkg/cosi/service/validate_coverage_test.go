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

	"google.golang.org/grpc/codes"

	cosi "sigs.k8s.io/container-object-storage-interface/proto"
	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
)

// TestBucketAccessesLimitBucketCountAndNames checks the COSI limit on buckets per BucketAccess,
// which is inclusive, and that every bucket name is validated. The RPC tests cover the same
// rejections through the API. This test pins the exact boundary.
func TestBucketAccessesLimitBucketCountAndNames(t *testing.T) {
	numbered := func(n int) []*cosi.DriverGrantBucketAccessRequest_AccessRequestedBucket {
		buckets := make([]*cosi.DriverGrantBucketAccessRequest_AccessRequestedBucket, 0, n)
		for i := range n {
			buckets = append(buckets, accessRequestedBucket(numberedBucketID(i)))
		}
		return buckets
	}

	if _, err := bucketAccesses(numbered(cositypes.MaxBucketsPerAccess)); err != nil {
		t.Fatalf("the limit itself was rejected: %v", err)
	}
	_, err := bucketAccesses(numbered(cositypes.MaxBucketsPerAccess + 1))
	wantCode(t, err, codes.InvalidArgument)

	bad := numbered(1)
	bad[0].BucketId = "Bad_Bucket"
	_, err = bucketAccesses(bad)
	wantCode(t, err, codes.InvalidArgument)
}
