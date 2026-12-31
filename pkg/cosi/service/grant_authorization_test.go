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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	cosi "sigs.k8s.io/container-object-storage-interface/proto"
)

type grantDenyingAuthorizer struct{ called bool }

func (*grantDenyingAuthorizer) Authorize(context.Context, string, map[string]string) error {
	return nil
}

func TestStaticLookupReservesRetainedSource(t *testing.T) {
	bucket := func(name, uid string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "objectstorage.k8s.io/v1alpha2", "kind": "Bucket",
			"metadata": map[string]interface{}{"name": name, "uid": uid},
			"spec":     map[string]interface{}{"driverName": "cosi.vsphere.vmware.com", "existingBucketID": "bc-old-uid", "deletionPolicy": "Retain", "parameters": map[string]interface{}{"objectStore": "team-a/store-a", "project": "p1"}, "bucketClaimRef": map[string]interface{}{"name": "new-claim", "namespace": "target"}},
		}}
	}
	source := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "objectstorage.k8s.io/v1alpha2", "kind": "Bucket",
		"metadata": map[string]interface{}{"name": "bc-old-uid", "uid": "source-uid", "resourceVersion": "1", "annotations": map[string]interface{}{"objectstorage.k8.io/bucketclaim-being-deleted": ""}},
		"spec":     map[string]interface{}{"driverName": "cosi.vsphere.vmware.com", "deletionPolicy": "Retain", "parameters": map[string]interface{}{"objectStore": "team-a/store-a", "project": "p1"}, "bucketClaimRef": map[string]interface{}{"name": "old-claim", "namespace": "source", "uid": "old-uid"}},
		"status":   map[string]interface{}{"bucketID": "bc-old-uid"},
	}}
	ns := func(name string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]interface{}{"name": name, "labels": map[string]interface{}{"vmware-system-vcf/project-id": "p1"}}}}
	}
	policy := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "objectstorage.vsphere.vmware.com/v1alpha1", "kind": "ObjectStoreAccessPolicy", "metadata": map[string]interface{}{"name": "default", "namespace": "target"},
		"spec": map[string]interface{}{"allowedObjectStore": []interface{}{map[string]interface{}{"namespace": "team-a", "name": "store-a"}}},
	}}
	listKinds := map[schema.GroupVersionResource]string{bucketGVR: "BucketList"}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds, source, bucket("static-one", "one-uid"), ns("source"), ns("target"), policy)
	a := NewBucketClaimAuthorizer(client).(*bucketClaimAuthorizer)
	params := map[string]string{"objectStore": "team-a/store-a", "project": "p1"}
	ctx := context.Background()
	conflictOnce := true
	client.PrependReactor("update", "buckets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if conflictOnce {
			conflictOnce = false
			return true, nil, apierrors.NewConflict(schema.GroupResource{Group: "objectstorage.k8s.io", Resource: "buckets"}, "bc-old-uid", nil)
		}
		return false, nil, nil
	})
	if got := status.Code(a.AuthorizeStaticLookup(ctx, "bc-old-uid", params)); got != codes.Unavailable {
		t.Fatalf("conflicted reservation code = %v, want Unavailable", got)
	}
	if err := a.AuthorizeStaticLookup(ctx, "bc-old-uid", params); err != nil {
		t.Fatalf("first reservation failed: %v", err)
	}
	reserved, err := client.Resource(bucketGVR).Get(ctx, "bc-old-uid", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if reserved.GetAnnotations()[staticBindingAnnotation] != "static-one/one-uid" {
		t.Fatalf("reservation = %v", reserved.GetAnnotations())
	}
	if err := a.AuthorizeStaticLookup(ctx, "bc-old-uid", params); err != nil {
		t.Fatalf("repeat reservation failed: %v", err)
	}
	if _, err := client.Resource(bucketGVR).Create(ctx, bucket("static-two", "two-uid"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := status.Code(a.AuthorizeStaticLookup(ctx, "bc-old-uid", params)); got != codes.FailedPrecondition {
		t.Fatalf("duplicate adoption code = %v, want FailedPrecondition", got)
	}
	previous, err := client.Resource(bucketGVR).Get(ctx, "static-one", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	previous.SetAnnotations(map[string]string{"objectstorage.k8.io/bucketclaim-being-deleted": ""})
	if _, err := client.Resource(bucketGVR).Update(ctx, previous, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := a.AuthorizeStaticLookup(ctx, "bc-old-uid", params); err != nil {
		t.Fatalf("re-adoption after Retain failed: %v", err)
	}
	reserved, err = client.Resource(bucketGVR).Get(ctx, "bc-old-uid", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if reserved.GetAnnotations()[staticBindingAnnotation] != "static-two/two-uid" {
		t.Fatalf("transferred reservation = %v", reserved.GetAnnotations())
	}
}

func (a *grantDenyingAuthorizer) AuthorizeGrant(_ context.Context, account string, buckets []string, _ map[string]string) error {
	a.called = account == testUser && len(buckets) == 1 && buckets[0] == testBucket
	return status.Error(codes.PermissionDenied, "grant denied")
}

func TestGrantChecksAccessIdentityBeforeBackendMutation(t *testing.T) {
	f := newFixture()
	a := &grantDenyingAuthorizer{}
	f.srv.authorizer = a
	_, err := f.srv.DriverGrantBucketAccess(context.Background(), grantRequest(cosi.AccessMode_READ_WRITE))
	if status.Code(err) != codes.PermissionDenied || !a.called || len(f.be.calls) != 0 {
		t.Fatalf("code=%v called=%v backend calls=%v", status.Code(err), a.called, f.be.calls)
	}
}

func TestGrantAuthorizationUsesBoundBucketNotBackendName(t *testing.T) {
	makeObjects := func() (*unstructured.Unstructured, *unstructured.Unstructured, *unstructured.Unstructured, *unstructured.Unstructured, *unstructured.Unstructured) {
		access := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "objectstorage.k8s.io/v1alpha2", "kind": "BucketAccess",
			"metadata": map[string]interface{}{"name": "access", "namespace": "team-a", "uid": "access-uid"},
			"spec":     map[string]interface{}{"bucketClaims": []interface{}{map[string]interface{}{"bucketClaimName": "claim"}}},
			"status": map[string]interface{}{"accountID": "ba-access-uid", "accessedBuckets": []interface{}{
				map[string]interface{}{"bucketID": "bc-backend", "bucketName": "static-bucket", "bucketClaimName": "claim"},
			}},
		}}
		claim := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "objectstorage.k8s.io/v1alpha2", "kind": "BucketClaim",
			"metadata": map[string]interface{}{"name": "claim", "namespace": "team-a", "uid": "claim-uid"},
			"status":   map[string]interface{}{"boundBucketName": "static-bucket"},
		}}
		bucket := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "objectstorage.k8s.io/v1alpha2", "kind": "Bucket", "metadata": map[string]interface{}{"name": "static-bucket"},
			"spec": map[string]interface{}{"parameters": map[string]interface{}{"objectStore": "team-a/store-a"},
				"bucketClaimRef": map[string]interface{}{"name": "claim", "namespace": "team-a", "uid": "claim-uid"}},
			"status": map[string]interface{}{"bucketID": "bc-backend"},
		}}
		decoy := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "objectstorage.k8s.io/v1alpha2", "kind": "Bucket", "metadata": map[string]interface{}{"name": "bc-backend"},
			"spec": map[string]interface{}{"parameters": map[string]interface{}{"objectStore": "team-a/store-a"},
				"bucketClaimRef": map[string]interface{}{"name": "other", "namespace": "team-b", "uid": "other-uid"}},
		}}
		policy := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "objectstorage.vsphere.vmware.com/v1alpha1", "kind": "ObjectStoreAccessPolicy",
			"metadata": map[string]interface{}{"name": "default", "namespace": "team-a"},
			"spec":     map[string]interface{}{"allowedObjectStore": []interface{}{map[string]interface{}{"namespace": "team-a", "name": "store-a"}}},
		}}
		return access, claim, bucket, decoy, policy
	}
	for _, tc := range []struct {
		name   string
		mutate func(access, claim, bucket *unstructured.Unstructured)
		want   codes.Code
	}{
		{name: "static bucket and colliding name", want: codes.OK},
		{name: "wrong claim UID", mutate: func(_, claim, _ *unstructured.Unstructured) { claim.SetUID("different") }, want: codes.FailedPrecondition},
		{name: "wrong bucket ID", mutate: func(_, _, bucket *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(bucket.Object, "bc-other", "status", "bucketID")
		}, want: codes.FailedPrecondition},
		{name: "static spec disagrees with status", mutate: func(_, _, bucket *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(bucket.Object, "bc-other", "spec", "existingBucketID")
		}, want: codes.FailedPrecondition},
		{name: "wrong claim binding", mutate: func(_, claim, _ *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(claim.Object, "other", "status", "boundBucketName")
		}, want: codes.FailedPrecondition},
		{name: "wrong account", mutate: func(access, _, _ *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(access.Object, "ba-other", "status", "accountID")
		}, want: codes.FailedPrecondition},
		{name: "unreferenced claim", mutate: func(access, _, _ *unstructured.Unstructured) {
			_ = unstructured.SetNestedSlice(access.Object, []interface{}{map[string]interface{}{"bucketClaimName": "other"}}, "spec", "bucketClaims")
		}, want: codes.FailedPrecondition},
		{name: "ambiguous bucket ID", mutate: func(access, _, _ *unstructured.Unstructured) {
			_ = unstructured.SetNestedSlice(access.Object, []interface{}{map[string]interface{}{"bucketID": "bc-backend", "bucketName": "static-bucket", "bucketClaimName": "claim"}, map[string]interface{}{"bucketID": "bc-backend", "bucketName": "bc-backend", "bucketClaimName": "other"}}, "status", "accessedBuckets")
		}, want: codes.FailedPrecondition},
	} {
		t.Run(tc.name, func(t *testing.T) {
			access, claim, bucket, decoy, policy := makeObjects()
			if tc.mutate != nil {
				tc.mutate(access, claim, bucket)
			}
			listKinds := map[schema.GroupVersionResource]string{{Group: "objectstorage.k8s.io", Version: "v1alpha2", Resource: "bucketaccesses"}: "BucketAccessList"}
			client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds, access, claim, bucket, decoy, policy)
			a := NewBucketClaimAuthorizer(client).(*bucketClaimAuthorizer)
			err := a.AuthorizeGrant(context.Background(), "ba-access-uid", []string{"bc-backend"}, map[string]string{"objectStore": "team-a/store-a"})
			if got := status.Code(err); got != tc.want {
				t.Fatalf("code = %v (%v), want %v", got, err, tc.want)
			}
		})
	}
}

func TestStaticSourceRequiresRetainedBucketAndSameProject(t *testing.T) {
	for _, tc := range []struct {
		name                                                  string
		project, sourceProject, targetProject, suffix, policy string
		oldClaimExists                                        bool
		want                                                  codes.Code
	}{
		{name: "matching project and retained source", project: "p1", sourceProject: "p1", targetProject: "p1", suffix: "old-uid", policy: "Retain", want: codes.OK},
		{name: "source project mismatch", project: "p1", sourceProject: "p2", targetProject: "p1", suffix: "old-uid", policy: "Retain", want: codes.PermissionDenied},
		{name: "target project mismatch", project: "p1", sourceProject: "p1", targetProject: "p2", suffix: "old-uid", policy: "Retain", want: codes.PermissionDenied},
		{name: "no project", sourceProject: "p1", targetProject: "p1", suffix: "old-uid", policy: "Retain", want: codes.PermissionDenied},
		{name: "wrong original UID", project: "p1", sourceProject: "p1", targetProject: "p1", suffix: "different", policy: "Retain", want: codes.PermissionDenied},
		{name: "delete policy", project: "p1", sourceProject: "p1", targetProject: "p1", suffix: "old-uid", policy: "Delete", want: codes.PermissionDenied},
		{name: "original claim still exists", project: "p1", sourceProject: "p1", targetProject: "p1", suffix: "old-uid", policy: "Retain", oldClaimExists: true, want: codes.FailedPrecondition},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bucket := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "objectstorage.k8s.io/v1alpha2", "kind": "Bucket",
				"metadata": map[string]interface{}{"name": "bc-old-uid", "annotations": map[string]interface{}{"objectstorage.k8.io/bucketclaim-being-deleted": ""}},
				"spec": map[string]interface{}{"driverName": "cosi.vsphere.vmware.com", "deletionPolicy": tc.policy,
					"parameters":     map[string]interface{}{"objectStore": "team-a/store-a", "project": "p1"},
					"bucketClaimRef": map[string]interface{}{"name": "old-claim", "namespace": "source", "uid": tc.suffix}},
				"status": map[string]interface{}{"bucketID": "bc-old-uid"},
			}}
			ns := func(name, project string) *unstructured.Unstructured {
				return &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]interface{}{"name": name, "labels": map[string]interface{}{"vmware-system-vcf/project-id": project}}}}
			}
			objects := []runtime.Object{bucket, ns("source", tc.sourceProject), ns("target", tc.targetProject)}
			if tc.oldClaimExists {
				objects = append(objects, &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "objectstorage.k8s.io/v1alpha2", "kind": "BucketClaim", "metadata": map[string]interface{}{"name": "old-claim", "namespace": "source"}}})
			}
			client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), objects...)
			a := NewBucketClaimAuthorizer(client).(*bucketClaimAuthorizer)
			adopted := &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{"driverName": "cosi.vsphere.vmware.com"}}}
			err := a.authorizeStaticSource(context.Background(), adopted, "bc-old-uid", "target", map[string]string{"objectStore": "team-a/store-a", "project": tc.project})
			if got := status.Code(err); got != tc.want {
				t.Fatalf("code = %v (%v), want %v", got, err, tc.want)
			}
		})
	}
}

func TestAuthorizeStaticSourceRejectsUnverifiableOwnership(t *testing.T) {
	makeSource := func() *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "objectstorage.k8s.io/v1alpha2", "kind": "Bucket",
			"metadata": map[string]interface{}{"name": "bc-old-uid", "annotations": map[string]interface{}{"objectstorage.k8.io/bucketclaim-being-deleted": ""}},
			"spec": map[string]interface{}{"driverName": "cosi.vsphere.vmware.com", "deletionPolicy": "Retain",
				"parameters":     map[string]interface{}{"objectStore": "team-a/store-a", "project": "p1"},
				"bucketClaimRef": map[string]interface{}{"name": "old-claim", "namespace": "source", "uid": "old-uid"}},
			"status": map[string]interface{}{"bucketID": "bc-old-uid"},
		}}
	}
	makeNamespace := func(name string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1", "kind": "Namespace",
			"metadata": map[string]interface{}{"name": name, "labels": map[string]interface{}{"vmware-system-vcf/project-id": "p1"}},
		}}
	}
	adopted := &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{"driverName": "cosi.vsphere.vmware.com"}}}
	params := map[string]string{"objectStore": "team-a/store-a", "project": "p1"}

	for _, tc := range []struct {
		name, resource, objectName, namespace string
		bucketID                              string
	}{
		{name: "non COSI bucket name", bucketID: "customer-bucket"},
		{name: "target namespace unavailable", resource: "namespaces", objectName: "target", bucketID: "bc-old-uid"},
		{name: "retained source unavailable", resource: "buckets", objectName: "bc-old-uid", bucketID: "bc-old-uid"},
		{name: "source namespace unavailable", resource: "namespaces", objectName: "source", bucketID: "bc-old-uid"},
		{name: "original claim unavailable", resource: "bucketclaims", objectName: "old-claim", namespace: "source", bucketID: "bc-old-uid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), makeSource(), makeNamespace("source"), makeNamespace("target"))
			if tc.resource != "" {
				client.PrependReactor("get", tc.resource, func(action k8stesting.Action) (bool, runtime.Object, error) {
					get := action.(k8stesting.GetAction)
					if get.GetName() == tc.objectName && action.GetNamespace() == tc.namespace {
						return true, nil, apierrors.NewServiceUnavailable("test API failure")
					}
					return false, nil, nil
				})
			}
			a := NewBucketClaimAuthorizer(client).(*bucketClaimAuthorizer)
			err := a.authorizeStaticSource(context.Background(), adopted, tc.bucketID, "target", params)
			want := codes.Unavailable
			if tc.name == "non COSI bucket name" {
				want = codes.PermissionDenied
			}
			if got := status.Code(err); got != want {
				t.Fatalf("code = %v (%v), want %v", got, err, want)
			}
		})
	}
}

func TestStaticGrantRequiresSameProjectRetainedSource(t *testing.T) {
	for _, tc := range []struct {
		name, sourceProject string
		want                codes.Code
	}{
		{name: "same project", sourceProject: "p1", want: codes.OK},
		{name: "different source project", sourceProject: "p2", want: codes.PermissionDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			access := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "objectstorage.k8s.io/v1alpha2", "kind": "BucketAccess",
				"metadata": map[string]interface{}{"name": "access", "namespace": "target", "uid": "access-uid"},
				"spec":     map[string]interface{}{"bucketClaims": []interface{}{map[string]interface{}{"bucketClaimName": "claim"}}},
				"status":   map[string]interface{}{"accountID": "ba-access-uid", "accessedBuckets": []interface{}{map[string]interface{}{"bucketID": "bc-old-uid", "bucketName": "static-bucket", "bucketClaimName": "claim"}}},
			}}
			claim := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "objectstorage.k8s.io/v1alpha2", "kind": "BucketClaim", "metadata": map[string]interface{}{"name": "claim", "namespace": "target", "uid": "claim-uid"},
				"status": map[string]interface{}{"boundBucketName": "static-bucket"},
			}}
			bucket := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "objectstorage.k8s.io/v1alpha2", "kind": "Bucket", "metadata": map[string]interface{}{"name": "static-bucket", "uid": "static-uid"},
				"spec":   map[string]interface{}{"driverName": "cosi.vsphere.vmware.com", "existingBucketID": "bc-old-uid", "parameters": map[string]interface{}{"objectStore": "team-a/store-a", "project": "p1"}, "bucketClaimRef": map[string]interface{}{"name": "claim", "namespace": "target", "uid": "claim-uid"}},
				"status": map[string]interface{}{"bucketID": "bc-old-uid"},
			}}
			source := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "objectstorage.k8s.io/v1alpha2", "kind": "Bucket", "metadata": map[string]interface{}{"name": "bc-old-uid", "annotations": map[string]interface{}{"objectstorage.k8.io/bucketclaim-being-deleted": "", staticBindingAnnotation: "static-bucket/static-uid"}},
				"spec":   map[string]interface{}{"driverName": "cosi.vsphere.vmware.com", "deletionPolicy": "Retain", "parameters": map[string]interface{}{"objectStore": "team-a/store-a", "project": "p1"}, "bucketClaimRef": map[string]interface{}{"name": "old-claim", "namespace": "source", "uid": "old-uid"}},
				"status": map[string]interface{}{"bucketID": "bc-old-uid"},
			}}
			ns := func(name, project string) *unstructured.Unstructured {
				return &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]interface{}{"name": name, "labels": map[string]interface{}{"vmware-system-vcf/project-id": project}}}}
			}
			policy := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "objectstorage.vsphere.vmware.com/v1alpha1", "kind": "ObjectStoreAccessPolicy", "metadata": map[string]interface{}{"name": "default", "namespace": "target"},
				"spec": map[string]interface{}{"allowedObjectStore": []interface{}{map[string]interface{}{"namespace": "team-a", "name": "store-a"}}},
			}}
			listKinds := map[schema.GroupVersionResource]string{{Group: "objectstorage.k8s.io", Version: "v1alpha2", Resource: "bucketaccesses"}: "BucketAccessList"}
			client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds, access, claim, bucket, source, ns("source", tc.sourceProject), ns("target", "p1"), policy)
			a := NewBucketClaimAuthorizer(client).(*bucketClaimAuthorizer)
			err := a.AuthorizeGrant(context.Background(), "ba-access-uid", []string{"bc-old-uid"}, map[string]string{"objectStore": "team-a/store-a", "project": "p1"})
			if got := status.Code(err); got != tc.want {
				t.Fatalf("code = %v (%v), want %v", got, err, tc.want)
			}
		})
	}
}

func TestStaticSourceWithoutProjectStaysInOriginalNamespace(t *testing.T) {
	source := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "objectstorage.k8s.io/v1alpha2", "kind": "Bucket",
		"metadata": map[string]interface{}{"name": "bc-old-uid", "annotations": map[string]interface{}{"objectstorage.k8.io/bucketclaim-being-deleted": ""}},
		"spec": map[string]interface{}{"driverName": "cosi.vsphere.vmware.com", "deletionPolicy": "Retain",
			"parameters":     map[string]interface{}{"objectStore": "team-a/store-a"},
			"bucketClaimRef": map[string]interface{}{"name": "old-claim", "namespace": "source", "uid": "old-uid"}},
		"status": map[string]interface{}{"bucketID": "bc-old-uid"},
	}}
	a := NewBucketClaimAuthorizer(dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), source)).(*bucketClaimAuthorizer)
	adopted := &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{"driverName": "cosi.vsphere.vmware.com"}}}
	params := map[string]string{"objectStore": "team-a/store-a"}
	if err := a.authorizeStaticSource(context.Background(), adopted, "bc-old-uid", "source", params); err != nil {
		t.Fatalf("same namespace must be allowed without a project label: %v", err)
	}
	if got := status.Code(a.authorizeStaticSource(context.Background(), adopted, "bc-old-uid", "other", params)); got != codes.PermissionDenied {
		t.Fatalf("cross-namespace adoption without a project label: %v", got)
	}
}
