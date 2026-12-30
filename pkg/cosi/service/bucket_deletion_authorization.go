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

// AuthorizeDelete identifies the original dynamic Bucket and its reserved static
// successor. A missing successor requires the driver to verify the backend is
// already absent before it allows the original Bucket to finalize.
func (a *bucketClaimAuthorizer) AuthorizeDelete(ctx context.Context, bucketID string, parameters map[string]string) (bool, error) {
	source, err := a.buckets.Get(ctx, bucketID, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if err := a.authorizeExternalStaticDelete(ctx, bucketID, parameters); err != nil {
			return false, err
		}
		return false, nil
	}
	if err != nil {
		return false, status.Errorf(codes.Unavailable, "unable to read original Bucket for deletion: %v", err)
	}
	ref, _, _ := unstructured.NestedStringMap(source.Object, "spec", "bucketClaimRef")
	p, _, _ := unstructured.NestedStringMap(source.Object, "spec", "parameters")
	sourceID, _, _ := unstructured.NestedString(source.Object, "status", "bucketID")
	staticID, _, _ := unstructured.NestedString(source.Object, "spec", "existingBucketID")
	initialDriver, _, _ := unstructured.NestedString(source.Object, "spec", "driverName")
	if ref["uid"] == "" || cositypes.BucketPrefix+ref["uid"] != bucketID || sourceID != bucketID || staticID != "" ||
		initialDriver != cositypes.Name ||
		p[cositypes.ParameterObjectStore] != parameters[cositypes.ParameterObjectStore] ||
		strings.TrimSpace(p[cositypes.ParameterProject]) != strings.TrimSpace(parameters[cositypes.ParameterProject]) {
		return false, status.Error(codes.FailedPrecondition, "original Bucket does not match the deletion request")
	}
	binding := source.GetAnnotations()[staticBindingAnnotation]
	if binding == "" {
		if source.GetDeletionTimestamp() == nil {
			return false, status.Error(codes.FailedPrecondition, "original Bucket is not being deleted")
		}
		policy, _, _ := unstructured.NestedString(source.Object, "spec", "deletionPolicy")
		if policy != "Delete" {
			return false, status.Error(codes.FailedPrecondition, "original Bucket is not configured for deletion")
		}
		return false, nil
	}
	deleting := strings.HasPrefix(binding, "deleting:")
	name, uid, ok := strings.Cut(strings.TrimPrefix(binding, "deleting:"), "/")
	if !ok || name == "" || uid == "" {
		return false, status.Error(codes.FailedPrecondition, "original Bucket has an invalid static binding")
	}
	adopted, err := a.buckets.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		// The sidecar may retry removal of the old retained Bucket after the
		// static Bucket is gone. Never delete a still-existing backend here.
		policy, _, _ := unstructured.NestedString(source.Object, "spec", "deletionPolicy")
		if !deleting || source.GetDeletionTimestamp() == nil || policy != "Delete" {
			return false, status.Error(codes.FailedPrecondition, "bound static Bucket no longer exists")
		}
		return true, nil
	}
	if err != nil {
		return false, status.Errorf(codes.Unavailable, "unable to read bound static Bucket: %v", err)
	}
	adoptedID, _, _ := unstructured.NestedString(adopted.Object, "spec", "existingBucketID")
	adoptedStatusID, _, _ := unstructured.NestedString(adopted.Object, "status", "bucketID")
	adoptedPolicy, _, _ := unstructured.NestedString(adopted.Object, "spec", "deletionPolicy")
	adoptedParams, _, _ := unstructured.NestedStringMap(adopted.Object, "spec", "parameters")
	adoptedRef, _, _ := unstructured.NestedStringMap(adopted.Object, "spec", "bucketClaimRef")
	sourceDriver, _, _ := unstructured.NestedString(source.Object, "spec", "driverName")
	adoptedDriver, _, _ := unstructured.NestedString(adopted.Object, "spec", "driverName")
	_, sourceClaimDeleting := source.GetAnnotations()["objectstorage.k8.io/bucketclaim-being-deleted"]
	_, adoptedClaimDeleting := adopted.GetAnnotations()["objectstorage.k8.io/bucketclaim-being-deleted"]
	sourcePolicy, _, _ := unstructured.NestedString(source.Object, "spec", "deletionPolicy")
	if string(adopted.GetUID()) != uid || adoptedID != bucketID || adoptedStatusID != bucketID ||
		adopted.GetDeletionTimestamp() == nil || adoptedPolicy != "Delete" || source.GetDeletionTimestamp() != nil || sourcePolicy != "Retain" ||
		!sourceClaimDeleting || sourceDriver == "" || sourceDriver != adoptedDriver ||
		(adoptedRef["uid"] != "" && !adoptedClaimDeleting) ||
		adoptedParams[cositypes.ParameterObjectStore] != parameters[cositypes.ParameterObjectStore] ||
		strings.TrimSpace(adoptedParams[cositypes.ParameterProject]) != strings.TrimSpace(parameters[cositypes.ParameterProject]) {
		return false, status.Error(codes.FailedPrecondition, "static Bucket does not hold a valid deletion binding")
	}
	if !deleting {
		if source.GetResourceVersion() == "" || source.GetUID() == "" {
			return false, status.Error(codes.FailedPrecondition, "original Bucket has no UID or resource version")
		}
		annotations := source.GetAnnotations()
		annotations[staticBindingAnnotation] = "deleting:" + binding
		source.SetAnnotations(annotations)
		if _, err := a.buckets.Update(ctx, source, metav1.UpdateOptions{}); err != nil {
			return false, status.Errorf(codes.Unavailable, "unable to reserve static bucket deletion: %v", err)
		}
	}
	return false, nil
}

func (a *bucketClaimAuthorizer) authorizeExternalStaticDelete(ctx context.Context, bucketID string, parameters map[string]string) error {
	var deleting *unstructured.Unstructured
	for next := ""; ; {
		page, err := a.buckets.List(ctx, metav1.ListOptions{Limit: 500, Continue: next})
		if err != nil {
			return status.Errorf(codes.Unavailable, "unable to list static Buckets for deletion: %v", err)
		}
		for i := range page.Items {
			item := &page.Items[i]
			id, _, _ := unstructured.NestedString(item.Object, "spec", "existingBucketID")
			p, _, _ := unstructured.NestedStringMap(item.Object, "spec", "parameters")
			if id != bucketID || p[cositypes.ParameterObjectStore] != parameters[cositypes.ParameterObjectStore] ||
				strings.TrimSpace(p[cositypes.ParameterProject]) != strings.TrimSpace(parameters[cositypes.ParameterProject]) {
				continue
			}
			if deleting != nil {
				return status.Error(codes.FailedPrecondition, "more than one static Bucket references this backend bucket")
			}
			deleting = item.DeepCopy()
		}
		next = page.GetContinue()
		if next == "" {
			break
		}
	}
	if deleting == nil {
		return status.Error(codes.FailedPrecondition, "no static Bucket authorizes deletion of this backend bucket")
	}
	ref, _, _ := unstructured.NestedStringMap(deleting.Object, "spec", "bucketClaimRef")
	id, _, _ := unstructured.NestedString(deleting.Object, "status", "bucketID")
	deletionPolicy, _, _ := unstructured.NestedString(deleting.Object, "spec", "deletionPolicy")
	driver, _, _ := unstructured.NestedString(deleting.Object, "spec", "driverName")
	_, claimDeleting := deleting.GetAnnotations()["objectstorage.k8.io/bucketclaim-being-deleted"]
	if deleting.GetUID() == "" || deleting.GetDeletionTimestamp() == nil || ref["name"] == "" || ref["namespace"] == "" ||
		id != bucketID || deletionPolicy != "Delete" || driver != cositypes.Name || !claimDeleting {
		return status.Error(codes.FailedPrecondition, "static Bucket is not in an authorized Delete finalization")
	}
	if project := strings.TrimSpace(parameters[cositypes.ParameterProject]); project != "" {
		namespace, err := a.namespaces.Get(ctx, ref["namespace"], metav1.GetOptions{})
		if err != nil {
			return status.Errorf(codes.Unavailable, "unable to read static Bucket namespace %q: %v", ref["namespace"], err)
		}
		if namespace.GetLabels()[a.projectLabel] != project {
			return status.Error(codes.PermissionDenied, "static Bucket namespace is not in the requested project")
		}
	}
	return nil
}
