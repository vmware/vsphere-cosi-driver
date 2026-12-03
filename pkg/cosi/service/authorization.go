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

// BucketClaimAuthorizer checks the BucketClass policy preserved in the
// intermediate Bucket object by the COSI controller.
type BucketClaimAuthorizer interface {
	Authorize(ctx context.Context, bucketID string, requestParameters map[string]string) error
}

type bucketClaimAuthorizer struct {
	buckets dynamic.ResourceInterface
}

// NewBucketClaimAuthorizer creates an authorizer backed by the cluster-scoped
// COSI Bucket resources. A Bucket contains the originating BucketClaim namespace
// and the BucketClass parameters used for provisioning.
func NewBucketClaimAuthorizer(client dynamic.Interface) BucketClaimAuthorizer {
	if client == nil {
		return nil
	}
	return &bucketClaimAuthorizer{buckets: client.Resource(bucketGVR)}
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

	claimRef, found, err := unstructured.NestedStringMap(bucket.Object, "spec", "bucketClaimRef")
	if err != nil || !found || claimRef["namespace"] == "" {
		return status.Errorf(codes.InvalidArgument, "COSI Bucket %q has no BucketClaim namespace", bucketID)
	}
	allowed, err := parseAllowedNamespaces(classParameters[cositypes.ParameterAllowedNamespaces])
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "COSI Bucket %q: %v", bucketID, err)
	}
	if _, ok := allowed[claimRef["namespace"]]; !ok {
		return status.Errorf(codes.PermissionDenied,
			"BucketClaim namespace %q is not allowed by BucketClass for bucket %q",
			claimRef["namespace"], bucketID)
	}
	return nil
}
