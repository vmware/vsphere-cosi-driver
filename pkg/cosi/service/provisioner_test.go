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

import "testing"

// TestWithBucketClaimAuthorizer verifies that the provisioner option installs
// the authorizer used by bucket operations.
func TestWithBucketClaimAuthorizer(t *testing.T) {
	authorizer := denyingBucketAuthorizer{}
	server := &ProvisionerServer{}
	WithBucketClaimAuthorizer(authorizer)(server)
	if server.authorizer == nil {
		t.Fatal("authorizer option did not configure the provisioner")
	}
}
