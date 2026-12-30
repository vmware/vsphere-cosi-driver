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

	"go.uber.org/zap/zapcore"
	"google.golang.org/grpc/codes"

	cosi "sigs.k8s.io/container-object-storage-interface/proto"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/backend"
)

// TestRejectedObjectStoreRequestIsLoggedAndRetryable covers the object store rejecting a request
// the driver generated. COSI should retry the call, and an operator should see the rejection in
// the log.
func TestRejectedObjectStoreRequestIsLoggedAndRetryable(t *testing.T) {
	for _, cause := range []error{backend.ErrInvalidRequest, backend.ErrConflict} {
		t.Run(cause.Error(), func(t *testing.T) {
			ff := newFaultFixture()
			logs := ff.logTo(zapcore.ErrorLevel)
			ff.fb.faults["CreateBucket"] = cause

			_, err := ff.srv.DriverCreateBucket(context.Background(), &cosi.DriverCreateBucketRequest{
				BucketId:   testBucket,
				Protocols:  []*cosi.ObjectProtocol{{Type: cosi.ObjectProtocol_S3}},
				Parameters: testBucketParameters(),
			})
			wantCode(t, err, codes.Unavailable)

			entries := logs.FilterMessage("object store rejected a driver request").All()
			if len(entries) != 1 {
				t.Fatalf("logged %d rejections, want 1", len(entries))
			}
			if got := entries[0].ContextMap()["operation"]; got != "create bucket" {
				t.Fatalf("logged operation = %v, want create bucket", got)
			}
		})
	}
}
