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
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	cosiv1alpha2 "sigs.k8s.io/container-object-storage-interface/client/apis/objectstorage/v1alpha2"
)

// provisioned reports whether a Supervisor object is provisioned. The sidecar
// of a newer Supervisor reports only the Provisioned condition, and an older
// one only readyToUse, so either one counts.
//
// TODO(CNAS-12765): drop the readyToUse fallback once the COSI client no
// longer has the field.
func provisioned(conditions []metav1.Condition, readyToUse *bool) bool {
	return meta.IsStatusConditionTrue(conditions, cosiv1alpha2.ProvisionedConditionType) ||
		ptr.Deref(readyToUse, false)
}
