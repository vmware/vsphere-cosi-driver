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

package vks

import (
	"errors"
	"slices"

	"k8s.io/utils/ptr"

	cosiv1alpha2 "sigs.k8s.io/container-object-storage-interface/client/apis/objectstorage/v1alpha2"
)

// annotationSupervisorBucketName records the Supervisor Bucket name on the
// guest claim, because no guest Bucket exists for status.boundBucketName.
const annotationSupervisorBucketName = "cosi.vsphere.vmware.com/supervisor-bucket-name"

// errExistingBucketName reports a guest claim that sets spec.existingBucketName,
// which names a guest Bucket that pvCOSI does not mirror to the Supervisor.
var errExistingBucketName = errors.New("spec.existingBucketName is not supported on this cluster")

// pvBucketClaim returns the pv copy of a guest BucketClaim, or
// errExistingBucketName when the guest sets spec.existingBucketName. The
// metadata comes from the namer alone.
func (n pvNamer) pvBucketClaim(guest *cosiv1alpha2.BucketClaim) (*cosiv1alpha2.BucketClaim, error) {
	if guest.Spec.ExistingBucketName != "" {
		return nil, errExistingBucketName
	}
	meta, err := n.objectMeta(guest)
	if err != nil {
		return nil, err
	}
	return &cosiv1alpha2.BucketClaim{
		ObjectMeta: meta,
		Spec: cosiv1alpha2.BucketClaimSpec{
			BucketClassName: guest.Spec.BucketClassName,
			Protocols:       slices.Clone(guest.Spec.Protocols),
		},
	}, nil
}

// guestClaimStatus returns the guest claim status for the pv claim's status,
// and the Supervisor Bucket name for annotationSupervisorBucketName.
//
// The result satisfies the BucketClaim status schema:
//   - readyToUse is required, so it is false when the pv reports none.
//   - boundBucketName and protocols cannot be removed once set, so the guest's
//     values are kept. boundBucketName is never derived from the pv: no guest
//     Bucket exists, so it stays as the guest has it.
//   - Condition types are limited to the conditions enum.
func guestClaimStatus(guest, pv cosiv1alpha2.BucketClaimStatus) (cosiv1alpha2.BucketClaimStatus, string) {
	out := cosiv1alpha2.BucketClaimStatus{
		BoundBucketName: guest.BoundBucketName,
		ReadyToUse:      ptr.To(pv.ReadyToUse != nil && *pv.ReadyToUse),
		Protocols:       slices.Clone(pv.Protocols),
	}
	if len(out.Protocols) == 0 {
		out.Protocols = slices.Clone(guest.Protocols)
	}
	// Mirrors the conditions items XValidation in bucketclaim_types.go
	// (BucketClaimStatus.Conditions).
	allowedTypes := []string{
		cosiv1alpha2.ProvisionedConditionType,
		cosiv1alpha2.ProvisionFailedConditionType,
		cosiv1alpha2.ResourcesValidatedConditionType,
	}
	for _, c := range pv.Conditions {
		if slices.Contains(allowedTypes, c.Type) {
			out.Conditions = append(out.Conditions, *c.DeepCopy())
		}
	}
	if pv.Error != nil {
		out.Error = pv.Error.DeepCopy()
	}
	return out, pv.BoundBucketName
}
