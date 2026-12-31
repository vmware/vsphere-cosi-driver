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

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// ObjectStoreReference identifies an ObjectStore by namespace and name.
type ObjectStoreReference struct {
	// Name is the ObjectStore name.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Namespace is the ObjectStore namespace.
	// +kubebuilder:validation:MinLength=1
	Namespace string `json:"namespace"`
}

// ObjectStoreAccessPolicySpec defines which ObjectStores may be used by
// BucketClaims in the policy namespace. An allowed ObjectStore also permits
// static BucketClaims to reference any valid bucket name in that store.
type ObjectStoreAccessPolicySpec struct {
	// AllowedObjectStore lists the ObjectStores allowed for this namespace,
	// including any valid backend bucket name used by a static BucketClaim.
	// +kubebuilder:validation:MinItems=1
	AllowedObjectStore []ObjectStoreReference `json:"allowedObjectStore"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=osap
// +kubebuilder:validation:XValidation:rule="self.metadata.name == 'default'",message="ObjectStoreAccessPolicy is a singleton resource; metadata.name must be 'default'."

// ObjectStoreAccessPolicy is the Schema for the objectstoreaccesspolicies API.
type ObjectStoreAccessPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec ObjectStoreAccessPolicySpec `json:"spec"`
}

// +kubebuilder:object:root=true

// ObjectStoreAccessPolicyList contains a list of ObjectStoreAccessPolicy.
type ObjectStoreAccessPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ObjectStoreAccessPolicy `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(scheme *runtime.Scheme) error {
		scheme.AddKnownTypes(SchemeGroupVersion, &ObjectStoreAccessPolicy{}, &ObjectStoreAccessPolicyList{})
		metav1.AddToGroupVersion(scheme, SchemeGroupVersion)
		return nil
	})
}
