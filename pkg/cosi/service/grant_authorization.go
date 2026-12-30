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
	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
)

const staticBindingAnnotation = "cosi.vsphere.vmware.com/static-binding"

// AuthorizeStaticLookup finds the unique pending static Bucket for the backend
// and records its UID on the retained source Bucket using a conditional update.
// This prevents two successful adoptions from racing on the same source.
func (a *bucketClaimAuthorizer) AuthorizeStaticLookup(ctx context.Context, bucketID string, parameters map[string]string) error {
	var adopted *unstructured.Unstructured
	for next := ""; ; {
		page, err := a.buckets.List(ctx, metav1.ListOptions{Limit: 500, Continue: next})
		if err != nil {
			return status.Errorf(codes.Unavailable, "unable to list Buckets for static adoption: %v", err)
		}
		for i := range page.Items {
			item := &page.Items[i]
			id, _, _ := unstructured.NestedString(item.Object, "spec", "existingBucketID")
			p, _, _ := unstructured.NestedStringMap(item.Object, "spec", "parameters")
			_, oldClaimDeleting := item.GetAnnotations()["objectstorage.k8.io/bucketclaim-being-deleted"]
			if id != bucketID || item.GetDeletionTimestamp() != nil || oldClaimDeleting ||
				p[cositypes.ParameterObjectStore] != parameters[cositypes.ParameterObjectStore] ||
				strings.TrimSpace(p[cositypes.ParameterProject]) != strings.TrimSpace(parameters[cositypes.ParameterProject]) {
				continue
			}
			if adopted != nil {
				return status.Error(codes.FailedPrecondition, "more than one active static Bucket references this backend bucket")
			}
			adopted = item.DeepCopy()
		}
		next = page.GetContinue()
		if next == "" {
			break
		}
	}
	if adopted == nil {
		return status.Error(codes.Unavailable, "static Bucket is not available for authorization")
	}
	ref, _, _ := unstructured.NestedStringMap(adopted.Object, "spec", "bucketClaimRef")
	if adopted.GetUID() == "" || ref["namespace"] == "" || ref["name"] == "" {
		return status.Error(codes.FailedPrecondition, "static Bucket has no UID or claim reference")
	}
	driver, _, _ := unstructured.NestedString(adopted.Object, "spec", "driverName")
	if driver != cositypes.Name {
		return status.Error(codes.FailedPrecondition, "static Bucket is not owned by this COSI driver")
	}
	if err := a.authorizeBucketObject(ctx, adopted, parameters); err != nil {
		return err
	}
	before, err := a.buckets.Get(ctx, bucketID, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		// The ObjectStoreAccessPolicy authorization above covers every valid
		// backend bucket name in this ObjectStore, including external buckets.
		return nil
	}
	if err != nil {
		return status.Errorf(codes.Unavailable, "unable to read static bucket provenance: %v", err)
	}
	if before.GetUID() == "" || before.GetResourceVersion() == "" {
		return status.Error(codes.FailedPrecondition, "retained source Bucket has no UID or resource version")
	}
	if err := a.authorizeStaticSource(ctx, adopted, bucketID, ref["namespace"], parameters); err != nil {
		return err
	}
	source, err := a.buckets.Get(ctx, bucketID, metav1.GetOptions{})
	if err != nil || before.GetResourceVersion() != source.GetResourceVersion() || before.GetUID() != source.GetUID() {
		return status.Error(codes.Unavailable, "retained source Bucket changed while authorizing adoption")
	}
	binding := adopted.GetName() + "/" + string(adopted.GetUID())
	annotations := source.GetAnnotations()
	if annotations[staticBindingAnnotation] == binding {
		return nil
	}
	if previous := annotations[staticBindingAnnotation]; previous != "" {
		if strings.HasPrefix(previous, "deleting:") {
			return status.Error(codes.FailedPrecondition, "retained source Bucket deletion is in progress")
		}
		if err := a.checkPreviousStaticBindingReleased(ctx, previous, bucketID, parameters); err != nil {
			return err
		}
	}
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[staticBindingAnnotation] = binding
	source.SetAnnotations(annotations)
	if _, err := a.buckets.Update(ctx, source, metav1.UpdateOptions{}); err != nil {
		return status.Errorf(codes.Unavailable, "unable to reserve retained source Bucket: %v", err)
	}
	return nil
}

func (a *bucketClaimAuthorizer) checkPreviousStaticBindingReleased(ctx context.Context, binding, bucketID string, parameters map[string]string) error {
	name, uid, ok := strings.Cut(binding, "/")
	if !ok || name == "" || uid == "" {
		return status.Error(codes.FailedPrecondition, "retained source Bucket has an invalid binding")
	}
	previous, err := a.buckets.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return status.Errorf(codes.Unavailable, "previous static Bucket is unavailable: %v", err)
	}
	ref, _, _ := unstructured.NestedStringMap(previous.Object, "spec", "bucketClaimRef")
	p, _, _ := unstructured.NestedStringMap(previous.Object, "spec", "parameters")
	id, _, _ := unstructured.NestedString(previous.Object, "spec", "existingBucketID")
	policy, _, _ := unstructured.NestedString(previous.Object, "spec", "deletionPolicy")
	_, claimDeleting := previous.GetAnnotations()["objectstorage.k8.io/bucketclaim-being-deleted"]
	if previous.GetDeletionTimestamp() != nil || string(previous.GetUID()) != uid || id != bucketID ||
		policy != "Retain" || !claimDeleting || ref["name"] == "" || ref["namespace"] == "" ||
		p[cositypes.ParameterObjectStore] != parameters[cositypes.ParameterObjectStore] ||
		strings.TrimSpace(p[cositypes.ParameterProject]) != strings.TrimSpace(parameters[cositypes.ParameterProject]) {
		return status.Error(codes.FailedPrecondition, "previous static Bucket has not safely released its binding")
	}
	_, err = a.claims.Namespace(ref["namespace"]).Get(ctx, ref["name"], metav1.GetOptions{})
	if err == nil {
		return status.Error(codes.FailedPrecondition, "previous static BucketClaim still exists")
	}
	if !apierrors.IsNotFound(err) {
		return status.Errorf(codes.Unavailable, "unable to check previous static BucketClaim: %v", err)
	}
	return nil
}

// AuthorizeGrant resolves the BucketAccess UID encoded by the sidecar in the
// account ID, then verifies each claim-to-Bucket binding before applying OSAP.
// Backend bucket IDs alone are not Kubernetes object names for static Buckets.
func (a *bucketClaimAuthorizer) AuthorizeGrant(ctx context.Context, account string, bucketIDs []string, parameters map[string]string) error {
	uid := strings.TrimPrefix(account, "ba-")
	if uid == "" || uid == account {
		return status.Error(codes.InvalidArgument, "invalid BucketAccess account ID")
	}
	var access *unstructured.Unstructured
	for next := ""; ; {
		page, err := a.accesses.List(ctx, metav1.ListOptions{Limit: 500, Continue: next})
		if err != nil {
			return status.Errorf(codes.Unavailable, "unable to list BucketAccess resources: %v", err)
		}
		for i := range page.Items {
			if string(page.Items[i].GetUID()) == uid {
				if access != nil {
					return status.Error(codes.FailedPrecondition, "BucketAccess UID is ambiguous")
				}
				access = page.Items[i].DeepCopy()
			}
		}
		next = page.GetContinue()
		if next == "" {
			break
		}
	}
	if access == nil {
		return status.Error(codes.Unavailable, "BucketAccess is not available for authorization")
	}
	if access.GetDeletionTimestamp() != nil || access.GetNamespace() == "" {
		return status.Error(codes.FailedPrecondition, "BucketAccess is deleting or has no namespace")
	}
	storedAccount, _, _ := unstructured.NestedString(access.Object, "status", "accountID")
	if storedAccount != account {
		return status.Error(codes.FailedPrecondition, "BucketAccess account does not match the grant")
	}
	accessed, found, err := unstructured.NestedSlice(access.Object, "status", "accessedBuckets")
	if err != nil || !found {
		return status.Error(codes.FailedPrecondition, "BucketAccess has no valid accessedBuckets")
	}
	claims, found, err := unstructured.NestedSlice(access.Object, "spec", "bucketClaims")
	if err != nil || !found {
		return status.Error(codes.FailedPrecondition, "BucketAccess has no valid bucketClaims")
	}
	for _, bucketID := range bucketIDs {
		var bucketName, claimName string
		matches := 0
		for _, item := range accessed {
			entry, ok := item.(map[string]interface{})
			if !ok || entry["bucketID"] != bucketID {
				continue
			}
			matches++
			bucketName, _ = entry["bucketName"].(string)
			claimName, _ = entry["bucketClaimName"].(string)
		}
		if matches != 1 || bucketName == "" || claimName == "" {
			return status.Errorf(codes.FailedPrecondition, "bucket %q has no unique BucketAccess binding", bucketID)
		}
		claimMatches := 0
		for _, item := range claims {
			if entry, ok := item.(map[string]interface{}); ok && entry["bucketClaimName"] == claimName {
				claimMatches++
			}
		}
		if claimMatches != 1 {
			return status.Error(codes.FailedPrecondition, "BucketAccess claim binding is missing or ambiguous")
		}
		claim, err := a.claims.Namespace(access.GetNamespace()).Get(ctx, claimName, metav1.GetOptions{})
		if err != nil {
			return status.Errorf(codes.Unavailable, "unable to read BucketClaim %s/%s: %v", access.GetNamespace(), claimName, err)
		}
		boundName, _, _ := unstructured.NestedString(claim.Object, "status", "boundBucketName")
		if claim.GetDeletionTimestamp() != nil || claim.GetUID() == "" || boundName != bucketName {
			return status.Error(codes.FailedPrecondition, "BucketClaim binding is not valid")
		}
		bucket, err := a.buckets.Get(ctx, bucketName, metav1.GetOptions{})
		if err != nil {
			return status.Errorf(codes.Unavailable, "unable to read Bucket %q: %v", bucketName, err)
		}
		ref, _, _ := unstructured.NestedStringMap(bucket.Object, "spec", "bucketClaimRef")
		actualID, _, _ := unstructured.NestedString(bucket.Object, "status", "bucketID")
		if bucket.GetDeletionTimestamp() != nil || ref["name"] != claimName || ref["namespace"] != access.GetNamespace() || ref["uid"] != string(claim.GetUID()) || actualID != bucketID {
			return status.Error(codes.FailedPrecondition, "Bucket identity does not match its claim and backend ID")
		}
		if err := a.authorizeBucketObject(ctx, bucket, parameters); err != nil {
			return err
		}
		staticID, _, _ := unstructured.NestedString(bucket.Object, "spec", "existingBucketID")
		if staticID != "" {
			if staticID != bucketID {
				return status.Error(codes.FailedPrecondition, "static Bucket ID does not match its recorded backend ID")
			}
			source, err := a.buckets.Get(ctx, staticID, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				// ObjectStore authorization above also permits external static
				// bucket names that have no COSI source Bucket.
			} else if err != nil {
				return status.Errorf(codes.Unavailable, "unable to read static bucket provenance: %v", err)
			} else {
				if err := a.authorizeStaticSource(ctx, bucket, staticID, access.GetNamespace(), parameters); err != nil {
					return err
				}
				if bucket.GetUID() == "" || source.GetAnnotations()[staticBindingAnnotation] != bucket.GetName()+"/"+string(bucket.GetUID()) {
					return status.Error(codes.FailedPrecondition, "static Bucket does not hold the retained source binding")
				}
			}
		}
	}
	return nil
}

// authorizeStaticSource requires a retained dynamic Bucket as the provenance
// record. An S3 name or a successful HeadBucket is not evidence of ownership.
func (a *bucketClaimAuthorizer) authorizeStaticSource(ctx context.Context, adopted *unstructured.Unstructured, bucketID, namespace string, parameters map[string]string) error {
	project := strings.TrimSpace(parameters[cositypes.ParameterProject])
	if !strings.HasPrefix(bucketID, cositypes.BucketPrefix) {
		return status.Error(codes.PermissionDenied, "static adoption requires a COSI-created bucket")
	}
	if project != "" {
		ns, err := a.namespaces.Get(ctx, namespace, metav1.GetOptions{})
		if err != nil {
			return status.Errorf(codes.Unavailable, "unable to read claim namespace: %v", err)
		}
		if ns.GetLabels()[a.projectLabel] != project {
			return status.Error(codes.PermissionDenied, "claim namespace is not in the bucket project")
		}
	}
	source, err := a.buckets.Get(ctx, bucketID, metav1.GetOptions{})
	if err != nil {
		return status.Errorf(codes.Unavailable, "retained source Bucket is unavailable: %v", err)
	}
	ref, _, _ := unstructured.NestedStringMap(source.Object, "spec", "bucketClaimRef")
	sourceParams, _, _ := unstructured.NestedStringMap(source.Object, "spec", "parameters")
	sourceID, _, _ := unstructured.NestedString(source.Object, "status", "bucketID")
	staticSourceID, _, _ := unstructured.NestedString(source.Object, "spec", "existingBucketID")
	deletionPolicy, _, _ := unstructured.NestedString(source.Object, "spec", "deletionPolicy")
	sourceDriver, _, _ := unstructured.NestedString(source.Object, "spec", "driverName")
	adoptedDriver, _, _ := unstructured.NestedString(adopted.Object, "spec", "driverName")
	_, claimDeleting := source.GetAnnotations()["objectstorage.k8.io/bucketclaim-being-deleted"]
	if source.GetDeletionTimestamp() != nil || !claimDeleting || staticSourceID != "" || deletionPolicy != "Retain" ||
		sourceID != bucketID || ref["name"] == "" || ref["namespace"] == "" || ref["uid"] == "" || cositypes.BucketPrefix+ref["uid"] != bucketID ||
		sourceDriver != cositypes.Name || sourceDriver != adoptedDriver ||
		sourceParams[cositypes.ParameterObjectStore] != parameters[cositypes.ParameterObjectStore] ||
		strings.TrimSpace(sourceParams[cositypes.ParameterProject]) != project {
		return status.Error(codes.PermissionDenied, "retained Bucket does not prove ownership in the requested project")
	}
	if project == "" {
		if ref["namespace"] != namespace {
			return status.Error(codes.PermissionDenied, "static adoption without a project is limited to the original namespace")
		}
	} else {
		originalNamespace, err := a.namespaces.Get(ctx, ref["namespace"], metav1.GetOptions{})
		if err != nil {
			return status.Errorf(codes.Unavailable, "unable to read source claim namespace: %v", err)
		}
		if originalNamespace.GetLabels()[a.projectLabel] != project {
			return status.Error(codes.PermissionDenied, "source namespace is not in the requested project")
		}
	}
	_, err = a.claims.Namespace(ref["namespace"]).Get(ctx, ref["name"], metav1.GetOptions{})
	if err == nil {
		return status.Error(codes.FailedPrecondition, "original BucketClaim still exists")
	}
	if !apierrors.IsNotFound(err) {
		return status.Errorf(codes.Unavailable, "unable to verify original BucketClaim deletion: %v", err)
	}
	return nil
}
