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

	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
)

// TestBucketClaimAuthorizer verifies that access is allowed only when the
// request's ObjectStore is authorized by the claim namespace policy.
func TestBucketClaimAuthorizer(t *testing.T) {
	parameters := testBucketParameters()
	bucket := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "objectstorage.k8s.io/v1alpha2",
		"kind":       "Bucket",
		"metadata": map[string]interface{}{
			"name": testBucket,
		},
		"spec": map[string]interface{}{
			"parameters": map[string]interface{}{
				cositypes.ParameterObjectStore: parameters[cositypes.ParameterObjectStore],
			},
			"bucketClaimRef": map[string]interface{}{
				"namespace": "team-a",
				"name":      "claim-a",
			},
		},
	}}
	policy := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": cositypes.ObjectStoreAccessPolicyGroup + "/" + cositypes.ObjectStoreAccessPolicyVersion,
		"kind":       "ObjectStoreAccessPolicy",
		"metadata": map[string]interface{}{
			"name":      "default",
			"namespace": "team-a",
		},
		"spec": map[string]interface{}{
			cositypes.ObjectStoreAccessPolicyAllowedObjectStoreField: []interface{}{
				map[string]interface{}{"name": "store-a", "namespace": "team-a"},
			},
		},
	}}
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), bucket, policy)
	authorizer := NewBucketClaimAuthorizer(client)

	if err := authorizer.Authorize(context.Background(), testBucket, testAccessParameters()); err != nil {
		t.Fatalf("allowed ObjectStore rejected: %v", err)
	}

	bucket.Object["spec"].(map[string]interface{})["bucketClaimRef"].(map[string]interface{})["namespace"] = "team-c"
	if _, err := client.Resource(bucketGVR).Update(context.Background(), bucket, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	err := authorizer.Authorize(context.Background(), testBucket, testAccessParameters())
	if got := status.Code(err); got != codes.PermissionDenied {
		t.Fatalf("code = %v (%v), want %v", got, err, codes.PermissionDenied)
	}

	bucket.Object["spec"].(map[string]interface{})["bucketClaimRef"].(map[string]interface{})["namespace"] = "team-a"
	if _, err := client.Resource(bucketGVR).Update(context.Background(), bucket, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := client.Resource(objectStoreAccessPolicyGVR).Namespace("team-a").Delete(
		context.Background(), "default", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	err = authorizer.Authorize(context.Background(), testBucket, testAccessParameters())
	if got := status.Code(err); got != codes.PermissionDenied {
		t.Fatalf("code = %v (%v), want %v for missing policy", got, err, codes.PermissionDenied)
	}

	requestParameters := testAccessParameters()
	requestParameters[cositypes.ParameterObjectStore] = "team-a/other-store"
	err = authorizer.Authorize(context.Background(), testBucket, requestParameters)
	if got := status.Code(err); got != codes.InvalidArgument {
		t.Fatalf("code = %v (%v), want %v", got, err, codes.InvalidArgument)
	}
}

// TestBucketClaimAuthorizerRequiresSameProject verifies that the Bucket's class and
// the request must name the same project.
func TestBucketClaimAuthorizerRequiresSameProject(t *testing.T) {
	newAuthorizer := func(classProject, namespaceProject string) BucketClaimAuthorizer {
		parameters := map[string]interface{}{cositypes.ParameterObjectStore: "team-a/store-a"}
		if classProject != "" {
			parameters[cositypes.ParameterProject] = classProject
		}
		bucket := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "objectstorage.k8s.io/v1alpha2",
			"kind":       "Bucket",
			"metadata":   map[string]interface{}{"name": testBucket},
			"spec": map[string]interface{}{
				"parameters":     parameters,
				"bucketClaimRef": map[string]interface{}{"namespace": "team-a", "name": "claim-a"},
			},
		}}
		policy := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": cositypes.ObjectStoreAccessPolicyGroup + "/" + cositypes.ObjectStoreAccessPolicyVersion,
			"kind":       "ObjectStoreAccessPolicy",
			"metadata":   map[string]interface{}{"name": "default", "namespace": "team-a"},
			"spec": map[string]interface{}{
				cositypes.ObjectStoreAccessPolicyAllowedObjectStoreField: []interface{}{
					map[string]interface{}{"name": "store-a", "namespace": "team-a"},
				},
			},
		}}
		namespace := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]interface{}{
				"name": "team-a", "labels": map[string]interface{}{"vmware-system-vcf/project-id": namespaceProject},
			},
		}}
		return NewBucketClaimAuthorizer(dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), bucket, policy, namespace))
	}

	for _, test := range []struct {
		name              string
		classProject      string
		requestProject    string
		namespaceProject  string
		overrideNamespace bool
		want              codes.Code
	}{
		{name: "both without a project", want: codes.OK},
		{name: "same project", classProject: "proj-a", requestProject: "proj-a", want: codes.OK},
		{name: "spaces ignored", classProject: "proj-a", requestProject: " proj-a ", want: codes.OK},
		{name: "different project", classProject: "proj-a", requestProject: "proj-b", want: codes.InvalidArgument},
		{name: "request lacks the project", classProject: "proj-a", want: codes.InvalidArgument},
		{name: "class lacks the project", requestProject: "proj-a", want: codes.InvalidArgument},
		{name: "namespace project differs", classProject: "proj-a", requestProject: "proj-a", namespaceProject: "proj-b", overrideNamespace: true, want: codes.PermissionDenied},
		{name: "namespace project missing", classProject: "proj-a", requestProject: "proj-a", overrideNamespace: true, want: codes.PermissionDenied},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := testAccessParameters()
			if test.requestProject != "" {
				request[cositypes.ParameterProject] = test.requestProject
			}
			namespaceProject := test.classProject
			if test.overrideNamespace {
				namespaceProject = test.namespaceProject
			}
			err := newAuthorizer(test.classProject, namespaceProject).Authorize(context.Background(), testBucket, request)
			if got := status.Code(err); got != test.want {
				t.Fatalf("code = %v (%v), want %v", got, err, test.want)
			}
		})
	}
}

// TestNewBucketClaimAuthorizerNilClient verifies that authorization is
// disabled when no Kubernetes client is configured.
func TestNewBucketClaimAuthorizerNilClient(t *testing.T) {
	if authorizer := NewBucketClaimAuthorizer(nil); authorizer != nil {
		t.Fatalf("nil client returned an authorizer: %T", authorizer)
	}
}

func TestBucketClaimAuthorizerUsesConfiguredProjectLabel(t *testing.T) {
	bucket := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "objectstorage.k8s.io/v1alpha2", "kind": "Bucket", "metadata": map[string]interface{}{"name": testBucket},
		"spec": map[string]interface{}{"parameters": map[string]interface{}{"objectStore": "team-a/store-a", "project": "p1"},
			"bucketClaimRef": map[string]interface{}{"name": "claim", "namespace": "team-a"}},
	}}
	policy := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "objectstorage.vsphere.vmware.com/v1alpha1", "kind": "ObjectStoreAccessPolicy", "metadata": map[string]interface{}{"name": "default", "namespace": "team-a"},
		"spec": map[string]interface{}{"allowedObjectStore": []interface{}{map[string]interface{}{"namespace": "team-a", "name": "store-a"}}},
	}}
	namespace := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]interface{}{"name": "team-a", "labels": map[string]interface{}{"example.com/project": "p1"}},
	}}
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), bucket, policy, namespace)
	a := NewBucketClaimAuthorizerWithProjectLabel(client, "example.com/project")
	if err := a.Authorize(context.Background(), testBucket, map[string]string{"objectStore": "team-a/store-a", "project": "p1"}); err != nil {
		t.Fatalf("configured project label rejected: %v", err)
	}
	if got := status.Code(NewBucketClaimAuthorizer(client).Authorize(context.Background(), testBucket, map[string]string{"objectStore": "team-a/store-a", "project": "p1"})); got != codes.PermissionDenied {
		t.Fatalf("unconfigured project label: %v", got)
	}
}

func TestPolicyAllowsStaticBucketsForEveryListedObjectStore(t *testing.T) {
	policy := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "objectstorage.vsphere.vmware.com/v1alpha1",
		"kind":       "ObjectStoreAccessPolicy",
		"metadata":   map[string]interface{}{"name": "default", "namespace": "team-a"},
		"spec": map[string]interface{}{
			"allowedObjectStore": []interface{}{map[string]interface{}{"namespace": "stores", "name": "store-a"}},
		},
	}}
	for _, tc := range []struct {
		name        string
		objectStore string
		want        bool
	}{
		{name: "listed store permits any bucket name", objectStore: "stores/store-a", want: true},
		{name: "unlisted store is denied", objectStore: "stores/store-b"},
		{name: "empty store is denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := policyAllowsObjectStore(policy, tc.objectStore); got != tc.want {
				t.Fatalf("policyAllowsObjectStore = %v, want %v", got, tc.want)
			}
		})
	}
}
