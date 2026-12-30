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
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	cosi "sigs.k8s.io/container-object-storage-interface/proto"
)

func TestAuthorizeBucketDeletion(t *testing.T) {
	for _, tc := range []struct {
		name                                            string
		sourceDeleting, bound, missing, adoptedDeleting bool
		deletingMarker                                  bool
		sourcePolicy, adoptedPolicy, adoptedUID         string
		wantMissing                                     bool
		want                                            codes.Code
	}{
		{name: "dynamic deletion", sourceDeleting: true, sourcePolicy: "Delete", want: codes.OK},
		{name: "source not deleting", sourcePolicy: "Delete", want: codes.FailedPrecondition},
		{name: "bound static deletion", bound: true, sourcePolicy: "Retain", adoptedDeleting: true, adoptedPolicy: "Delete", adoptedUID: "static-uid", want: codes.OK},
		{name: "static deletion retry", bound: true, deletingMarker: true, sourcePolicy: "Retain", adoptedDeleting: true, adoptedPolicy: "Delete", adoptedUID: "static-uid", want: codes.OK},
		{name: "retain static", bound: true, sourcePolicy: "Retain", adoptedDeleting: true, adoptedPolicy: "Retain", adoptedUID: "static-uid", want: codes.FailedPrecondition},
		{name: "static not deleting", bound: true, sourcePolicy: "Retain", adoptedPolicy: "Delete", adoptedUID: "static-uid", want: codes.FailedPrecondition},
		{name: "replaced static", bound: true, sourcePolicy: "Retain", adoptedDeleting: true, adoptedPolicy: "Delete", adoptedUID: "new-uid", want: codes.FailedPrecondition},
		{name: "source cannot delete while static exists", bound: true, sourceDeleting: true, sourcePolicy: "Delete", adoptedDeleting: true, adoptedPolicy: "Delete", adoptedUID: "static-uid", want: codes.FailedPrecondition},
		{name: "missing successor requires backend check", bound: true, missing: true, sourceDeleting: true, sourcePolicy: "Delete", wantMissing: true, want: codes.OK},
		{name: "missing successor without source deletion", bound: true, missing: true, sourcePolicy: "Retain", want: codes.FailedPrecondition},
	} {
		t.Run(tc.name, func(t *testing.T) {
			annotations := map[string]interface{}{"objectstorage.k8.io/bucketclaim-being-deleted": ""}
			if tc.bound {
				binding := "static/static-uid"
				if tc.missing || tc.deletingMarker {
					binding = "deleting:" + binding
				}
				annotations[staticBindingAnnotation] = binding
			}
			metadata := map[string]interface{}{"name": "bc-old-uid", "uid": "source-uid", "resourceVersion": "1", "annotations": annotations}
			if tc.sourceDeleting {
				metadata["deletionTimestamp"] = "2026-01-01T00:00:00Z"
			}
			source := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "objectstorage.k8s.io/v1alpha2", "kind": "Bucket", "metadata": metadata,
				"spec": map[string]interface{}{"driverName": "cosi.vsphere.vmware.com", "deletionPolicy": tc.sourcePolicy,
					"parameters":     map[string]interface{}{"objectStore": "team-a/store-a", "project": "p1"},
					"bucketClaimRef": map[string]interface{}{"uid": "old-uid"}},
				"status": map[string]interface{}{"bucketID": "bc-old-uid"},
			}}
			objects := []runtime.Object{source}
			if tc.bound && !tc.missing {
				meta := map[string]interface{}{"name": "static", "uid": tc.adoptedUID, "annotations": map[string]interface{}{"objectstorage.k8.io/bucketclaim-being-deleted": ""}}
				if tc.adoptedDeleting {
					meta["deletionTimestamp"] = "2026-01-01T00:00:00Z"
				}
				objects = append(objects, &unstructured.Unstructured{Object: map[string]interface{}{
					"apiVersion": "objectstorage.k8s.io/v1alpha2", "kind": "Bucket", "metadata": meta,
					"spec": map[string]interface{}{"driverName": "cosi.vsphere.vmware.com", "existingBucketID": "bc-old-uid", "deletionPolicy": tc.adoptedPolicy,
						"parameters":     map[string]interface{}{"objectStore": "team-a/store-a", "project": "p1"},
						"bucketClaimRef": map[string]interface{}{"uid": "new-uid"}},
					"status": map[string]interface{}{"bucketID": "bc-old-uid"},
				}})
			}
			a := NewBucketClaimAuthorizer(dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), objects...)).(*bucketClaimAuthorizer)
			missing, err := a.AuthorizeDelete(context.Background(), "bc-old-uid", map[string]string{"objectStore": "team-a/store-a", "project": "p1"})
			if got := status.Code(err); got != tc.want || missing != tc.wantMissing {
				t.Fatalf("code=%v missing=%v error=%v, want code=%v missing=%v", got, missing, err, tc.want, tc.wantMissing)
			}
			if tc.name == "bound static deletion" && err == nil {
				updated, getErr := a.buckets.Get(context.Background(), "bc-old-uid", metav1.GetOptions{})
				if getErr != nil {
					t.Fatal(getErr)
				}
				if updated.GetAnnotations()[staticBindingAnnotation] != "deleting:static/static-uid" {
					t.Fatalf("deletion reservation was not recorded: %v", updated.GetAnnotations())
				}
			}
		})
	}
}

type verifyMissingAuthorizer struct{ allowTestBucketAuthorizer }

func (verifyMissingAuthorizer) AuthorizeDelete(context.Context, string, map[string]string) (bool, error) {
	return true, nil
}

func TestDeleteNeverRemovesBackendWhenMissingCheckFindsIt(t *testing.T) {
	f := newFixture()
	f.srv.authorizer = verifyMissingAuthorizer{}
	req := &cosi.DriverDeleteBucketRequest{BucketId: testBucket, Parameters: testAccessParameters()}
	_, err := f.srv.DriverDeleteBucket(context.Background(), req)
	if status.Code(err) != codes.FailedPrecondition || !f.be.buckets[testBucket] || f.be.count("DeleteBucket") != 0 {
		t.Fatalf("unexpected deletion of existing backend: error=%v calls=%v", err, f.be.calls)
	}
	delete(f.be.buckets, testBucket)
	if _, err := f.srv.DriverDeleteBucket(context.Background(), req); err != nil || f.be.count("DeleteBucket") != 0 {
		t.Fatalf("absent backend cleanup: error=%v calls=%v", err, f.be.calls)
	}
}
