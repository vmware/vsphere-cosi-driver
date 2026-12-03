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

	cosi "sigs.k8s.io/container-object-storage-interface/proto"
)

// TestDriverGetInfoReportsS3Only verifies the protocol advertised to the COSI
// sidecar and keeps the public driver contract intentionally narrow.
func TestDriverGetInfoReportsS3Only(t *testing.T) {
	response, err := (&IdentityServer{}).DriverGetInfo(context.Background(), &cosi.DriverGetInfoRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(response.GetSupportedProtocols()) != 1 ||
		response.GetSupportedProtocols()[0].GetType() != cosi.ObjectProtocol_S3 {
		t.Fatalf("supported protocols = %v, want only S3", response.GetSupportedProtocols())
	}
}
