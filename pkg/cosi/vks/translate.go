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

	cosiv1alpha2 "sigs.k8s.io/container-object-storage-interface/client/apis/objectstorage/v1alpha2"
)

// errExistingBucketName reports a guest claim that sets spec.existingBucketName.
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
