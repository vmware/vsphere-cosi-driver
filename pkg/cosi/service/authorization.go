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
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
)

var bucketGVR = schema.GroupVersionResource{
	Group: "objectstorage.k8s.io", Version: "v1alpha2", Resource: "buckets",
}

var objectStoreAccessPolicyGVR = schema.GroupVersionResource{
	Group:    cositypes.ObjectStoreAccessPolicyGroup,
	Version:  cositypes.ObjectStoreAccessPolicyVersion,
	Resource: cositypes.ObjectStoreAccessPolicyResource,
}

// BucketClaimAuthorizer checks the ObjectStoreAccessPolicy in the
// BucketClaim namespace and the ObjectStore selected by the BucketClass.
type BucketClaimAuthorizer interface {
	Authorize(ctx context.Context, bucketID string, requestParameters map[string]string) error
}

type bucketClaimAuthorizer struct {
	buckets      dynamic.ResourceInterface
	policies     dynamic.NamespaceableResourceInterface
	claims       dynamic.NamespaceableResourceInterface
	accesses     dynamic.NamespaceableResourceInterface
	namespaces   dynamic.ResourceInterface
	projectLabel string
}

const defaultProjectLabel = "vmware-system-vcf/project-id"

// NewBucketClaimAuthorizer creates an authorizer backed by the cluster-scoped
// COSI Bucket resources and namespace-scoped ObjectStoreAccessPolicy resources.
func NewBucketClaimAuthorizer(client dynamic.Interface) BucketClaimAuthorizer {
	return NewBucketClaimAuthorizerWithProjectLabel(client, "")
}

// NewBucketClaimAuthorizerWithProjectLabel allows a deployment to select the
// WCP-provided namespace project label when its final name is available.
func NewBucketClaimAuthorizerWithProjectLabel(client dynamic.Interface, projectLabel string) BucketClaimAuthorizer {
	if client == nil {
		return nil
	}
	if projectLabel == "" {
		projectLabel = defaultProjectLabel
	}
	return &bucketClaimAuthorizer{
		buckets:      client.Resource(bucketGVR),
		policies:     client.Resource(objectStoreAccessPolicyGVR),
		claims:       client.Resource(schema.GroupVersionResource{Group: "objectstorage.k8s.io", Version: "v1alpha2", Resource: "bucketclaims"}),
		accesses:     client.Resource(schema.GroupVersionResource{Group: "objectstorage.k8s.io", Version: "v1alpha2", Resource: "bucketaccesses"}),
		namespaces:   client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}),
		projectLabel: projectLabel,
	}
}

func (a *bucketClaimAuthorizer) Authorize(
	ctx context.Context, bucketID string, requestParameters map[string]string) error {
	bucket, err := a.buckets.Get(ctx, bucketID, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return status.Errorf(codes.Unavailable, "COSI Bucket %q is not available for authorization", bucketID)
	}
	if err != nil {
		return status.Errorf(codes.Unavailable, "unable to read COSI Bucket %q for authorization: %v", bucketID, err)
	}
	return a.authorizeBucketObject(ctx, bucket, requestParameters)
}

func (a *bucketClaimAuthorizer) authorizeBucketObject(
	ctx context.Context, bucket *unstructured.Unstructured, requestParameters map[string]string) error {
	bucketID := bucket.GetName()
	classParameters, found, err := unstructured.NestedStringMap(bucket.Object, "spec", "parameters")
	if err != nil || !found {
		return status.Errorf(codes.InvalidArgument, "COSI Bucket %q has no BucketClass parameters", bucketID)
	}
	if err := validateBucketClassParameters(classParameters); err != nil {
		return err
	}
	if classParameters[cositypes.ParameterObjectStore] != requestParameters[cositypes.ParameterObjectStore] {
		return status.Errorf(codes.InvalidArgument,
			"COSI Bucket %q selects ObjectStore %q, request selects %q",
			bucketID, classParameters[cositypes.ParameterObjectStore], requestParameters[cositypes.ParameterObjectStore])
	}
	if classProject, requestProject := strings.TrimSpace(classParameters[cositypes.ParameterProject]),
		strings.TrimSpace(requestParameters[cositypes.ParameterProject]); classProject != requestProject {
		return status.Errorf(codes.InvalidArgument,
			"COSI Bucket %q selects project %q, request selects %q", bucketID, classProject, requestProject)
	}

	claimRef, found, err := unstructured.NestedStringMap(bucket.Object, "spec", "bucketClaimRef")
	if err != nil || !found || claimRef["namespace"] == "" {
		return status.Errorf(codes.InvalidArgument, "COSI Bucket %q has no BucketClaim namespace", bucketID)
	}
	claimNamespace := claimRef["namespace"]
	if project := strings.TrimSpace(classParameters[cositypes.ParameterProject]); project != "" {
		namespace, err := a.namespaces.Get(ctx, claimNamespace, metav1.GetOptions{})
		if err != nil {
			return status.Errorf(codes.Unavailable, "unable to read BucketClaim namespace %q: %v", claimNamespace, err)
		}
		if namespace.GetLabels()[a.projectLabel] != project {
			return status.Errorf(codes.PermissionDenied, "BucketClaim namespace %q does not belong to project %q", claimNamespace, project)
		}
	}
	policy, err := a.policies.Namespace(claimNamespace).Get(
		ctx, cositypes.ObjectStoreAccessPolicyName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return status.Errorf(codes.PermissionDenied,
			"ObjectStore %q is not allowed: ObjectStoreAccessPolicy %q is missing in namespace %q",
			classParameters[cositypes.ParameterObjectStore], cositypes.ObjectStoreAccessPolicyName, claimNamespace)
	}
	if err != nil {
		return status.Errorf(codes.Unavailable,
			"unable to read ObjectStoreAccessPolicy in namespace %q: %v", claimNamespace, err)
	}
	if !policyAllowsObjectStore(policy, classParameters[cositypes.ParameterObjectStore]) {
		return status.Errorf(codes.PermissionDenied,
			"ObjectStore %q is not allowed by ObjectStoreAccessPolicy in namespace %q for bucket %q",
			classParameters[cositypes.ParameterObjectStore], claimNamespace, bucketID)
	}
	return nil
}

func policyAllowsObjectStore(policy *unstructured.Unstructured, objectStore string) bool {
	if policy == nil {
		return false
	}
	entries, found, err := unstructured.NestedSlice(
		policy.Object, "spec", cositypes.ObjectStoreAccessPolicyAllowedObjectStoreField)
	if err != nil || !found {
		return false
	}
	for _, entry := range entries {
		values, ok := entry.(map[string]interface{})
		if !ok {
			continue
		}
		name, nameOK := values["name"].(string)
		namespace, namespaceOK := values["namespace"].(string)
		if nameOK && namespaceOK && namespace+"/"+name == objectStore {
			return true
		}
	}
	return false
}
