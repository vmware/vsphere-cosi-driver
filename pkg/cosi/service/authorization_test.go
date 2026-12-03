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

func TestParseAllowedNamespaces(t *testing.T) {
	got, err := parseAllowedNamespaces(`["team-a","team-b"]`)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %v, want two namespaces", got)
	}

	for _, value := range []string{"", "[]", `["team_a"]`, `["team-a","team-a"]`, "team-a"} {
		if _, err := parseAllowedNamespaces(value); err == nil {
			t.Errorf("parseAllowedNamespaces(%q) succeeded", value)
		}
	}
}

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
				cositypes.ParameterObjectStore:       parameters[cositypes.ParameterObjectStore],
				cositypes.ParameterAllowedNamespaces: parameters[cositypes.ParameterAllowedNamespaces],
			},
			"bucketClaimRef": map[string]interface{}{
				"namespace": "team-a",
				"name":      "claim-a",
			},
		},
	}}
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), bucket)
	authorizer := NewBucketClaimAuthorizer(client)

	if err := authorizer.Authorize(context.Background(), testBucket, testAccessParameters()); err != nil {
		t.Fatalf("allowed namespace rejected: %v", err)
	}

	bucket.Object["spec"].(map[string]interface{})["bucketClaimRef"].(map[string]interface{})["namespace"] = "team-c"
	if _, err := client.Resource(bucketGVR).Update(context.Background(), bucket, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	err := authorizer.Authorize(context.Background(), testBucket, testAccessParameters())
	if got := status.Code(err); got != codes.PermissionDenied {
		t.Fatalf("code = %v (%v), want %v", got, err, codes.PermissionDenied)
	}

	requestParameters := testAccessParameters()
	requestParameters[cositypes.ParameterObjectStore] = "team-a/other-store"
	err = authorizer.Authorize(context.Background(), testBucket, requestParameters)
	if got := status.Code(err); got != codes.InvalidArgument {
		t.Fatalf("code = %v (%v), want %v", got, err, codes.InvalidArgument)
	}
}
