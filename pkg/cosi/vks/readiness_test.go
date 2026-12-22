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
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	cosiv1alpha2 "sigs.k8s.io/container-object-storage-interface/client/apis/objectstorage/v1alpha2"
)

func TestProvisioned(t *testing.T) {
	condition := func(conditionType string, status metav1.ConditionStatus) []metav1.Condition {
		return []metav1.Condition{{Type: conditionType, Status: status}}
	}
	tests := []struct {
		name       string
		conditions []metav1.Condition
		readyToUse *bool
		want       bool
	}{
		{"nothing is reported", nil, nil, false},
		{"the condition is true", condition(cosiv1alpha2.ProvisionedConditionType, metav1.ConditionTrue), nil, true},
		{"the condition is false", condition(cosiv1alpha2.ProvisionedConditionType, metav1.ConditionFalse), nil, false},
		{"the condition is unknown", condition(cosiv1alpha2.ProvisionedConditionType, metav1.ConditionUnknown), nil, false},
		{"another condition is true", condition("ProvisionFailed", metav1.ConditionTrue), nil, false},
		{"readyToUse is true", nil, ptr.To(true), true},
		{"readyToUse is false", nil, ptr.To(false), false},
		{"both are negative", condition(cosiv1alpha2.ProvisionedConditionType, metav1.ConditionFalse), ptr.To(false), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := provisioned(tc.conditions, tc.readyToUse); got != tc.want {
				t.Errorf("provisioned() = %v, want %v", got, tc.want)
			}
		})
	}
}
