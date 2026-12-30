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
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"

	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
)

const allowedObjectStoreField = cositypes.ObjectStoreAccessPolicyAllowedObjectStoreField

// authorizationBucket is a COSI Bucket that selects team-a/store-a for a claim in team-a.
func authorizationBucket() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "objectstorage.k8s.io/v1alpha2",
		"kind":       "Bucket",
		"metadata":   map[string]any{"name": testBucket},
		"spec": map[string]any{
			"parameters":     map[string]any{cositypes.ParameterObjectStore: "team-a/store-a"},
			"bucketClaimRef": map[string]any{"namespace": "team-a", "name": "claim-a"},
		},
	}}
}

// authorizationPolicy is the team-a ObjectStoreAccessPolicy, which allows team-a/store-a.
func authorizationPolicy() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": cositypes.ObjectStoreAccessPolicyGroup + "/" + cositypes.ObjectStoreAccessPolicyVersion,
		"kind":       "ObjectStoreAccessPolicy",
		"metadata":   map[string]any{"name": cositypes.ObjectStoreAccessPolicyName, "namespace": "team-a"},
		"spec": map[string]any{
			allowedObjectStoreField: []any{
				map[string]any{"name": "store-a", "namespace": "team-a"},
			},
		},
	}}
}

// objectSpec returns the spec map of an object built by the helpers above.
func objectSpec(obj *unstructured.Unstructured) map[string]any {
	return obj.Object["spec"].(map[string]any)
}

// authorizerFor returns a BucketClaimAuthorizer over a fake cluster that holds objects.
func authorizerFor(objects ...runtime.Object) BucketClaimAuthorizer {
	return NewBucketClaimAuthorizer(dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), objects...))
}

// TestBucketClaimAuthorizerRejectsBucketNotInCluster checks that a Bucket the cluster does
// not have is retryable, not denied, because the Bucket may still be on its way.
func TestBucketClaimAuthorizerRejectsBucketNotInCluster(t *testing.T) {
	err := authorizerFor(authorizationPolicy()).Authorize(context.Background(), testBucket, testAccessParameters())
	wantCode(t, err, codes.Unavailable)
}

// TestBucketClaimAuthorizerRejectsIncompleteBucket covers a COSI Bucket that does not name
// its BucketClass parameters or its BucketClaim namespace.
func TestBucketClaimAuthorizerRejectsIncompleteBucket(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(bucket *unstructured.Unstructured)
	}{
		{name: "no class parameters", edit: func(bucket *unstructured.Unstructured) {
			delete(objectSpec(bucket), "parameters")
		}},
		{name: "class parameter the driver does not accept", edit: func(bucket *unstructured.Unstructured) {
			objectSpec(bucket)["parameters"].(map[string]any)["quota"] = "100Gi"
		}},
		{name: "no claim reference", edit: func(bucket *unstructured.Unstructured) {
			delete(objectSpec(bucket), "bucketClaimRef")
		}},
		{name: "claim reference without a namespace", edit: func(bucket *unstructured.Unstructured) {
			objectSpec(bucket)["bucketClaimRef"] = map[string]any{"name": "claim-a"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bucket := authorizationBucket()
			tc.edit(bucket)
			err := authorizerFor(bucket, authorizationPolicy()).Authorize(
				context.Background(), testBucket, testAccessParameters())
			wantCode(t, err, codes.InvalidArgument)
		})
	}
}

// TestBucketClaimAuthorizerReportsUnreadableObjects covers API errors other than NotFound
// for either object. They may clear on retry, so the driver reports Unavailable.
func TestBucketClaimAuthorizerReportsUnreadableObjects(t *testing.T) {
	for _, resource := range []string{"buckets", "objectstoreaccesspolicies"} {
		t.Run(resource, func(t *testing.T) {
			client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), authorizationBucket(), authorizationPolicy())
			client.PrependReactor("get", resource, func(clienttesting.Action) (bool, runtime.Object, error) {
				return true, nil, errInjected
			})
			err := NewBucketClaimAuthorizer(client).Authorize(context.Background(), testBucket, testAccessParameters())
			wantCode(t, err, codes.Unavailable)
		})
	}
}

// TestBucketClaimAuthorizerReadsAllowedObjectStores covers the shapes of the policy's
// allowed-ObjectStore list: a list that names other stores, a missing or non-list field,
// and entries the driver cannot use.
func TestBucketClaimAuthorizerReadsAllowedObjectStores(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(policy *unstructured.Unstructured)
		want codes.Code
	}{
		{name: "another ObjectStore only", want: codes.PermissionDenied, edit: func(policy *unstructured.Unstructured) {
			objectSpec(policy)[allowedObjectStoreField] = []any{map[string]any{"name": "store-b", "namespace": "team-a"}}
		}},
		{name: "same ObjectStore name in another namespace", want: codes.PermissionDenied, edit: func(policy *unstructured.Unstructured) {
			objectSpec(policy)[allowedObjectStoreField] = []any{map[string]any{"name": "store-a", "namespace": "team-b"}}
		}},
		{name: "no allowed ObjectStore field", want: codes.PermissionDenied, edit: func(policy *unstructured.Unstructured) {
			delete(objectSpec(policy), allowedObjectStoreField)
		}},
		{name: "allowed ObjectStore field is not a list", want: codes.PermissionDenied, edit: func(policy *unstructured.Unstructured) {
			objectSpec(policy)[allowedObjectStoreField] = "team-a/store-a"
		}},
		{name: "unusable entry before another ObjectStore", want: codes.PermissionDenied, edit: func(policy *unstructured.Unstructured) {
			objectSpec(policy)[allowedObjectStoreField] = []any{
				"store-a",
				map[string]any{"name": "store-b", "namespace": "team-a"},
			}
		}},
		{name: "unusable entries are skipped", want: codes.OK, edit: func(policy *unstructured.Unstructured) {
			objectSpec(policy)[allowedObjectStoreField] = []any{
				"store-a",
				map[string]any{"namespace": "team-a"},
				map[string]any{"name": "store-a", "namespace": "team-a"},
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := authorizationPolicy()
			tc.edit(policy)
			err := authorizerFor(authorizationBucket(), policy).Authorize(
				context.Background(), testBucket, testAccessParameters())
			wantCode(t, err, tc.want)
		})
	}
}

// TestPolicyAllowsObjectStoreFailsClosedWithoutPolicy checks that a missing policy allows
// nothing.
func TestPolicyAllowsObjectStoreFailsClosedWithoutPolicy(t *testing.T) {
	if policyAllowsObjectStore(nil, "team-a/store-a") {
		t.Fatal("a missing policy allowed an ObjectStore")
	}
}
