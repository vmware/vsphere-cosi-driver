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
	"fmt"
	"reflect"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/vks/config"
)

const (
	// The labels and the annotation record which guest cluster, namespace and object a copy belongs to,
	// for the Supervisor administrator. Change the cluster-uid key only by expand-contract.
	labelClusterUID     = "cosi.vsphere.vmware.com/cluster-uid"
	labelGuestNamespace = "cosi.vsphere.vmware.com/guest-namespace"
	annotationGuestName = "cosi.vsphere.vmware.com/guest-name"
)

// supervisorNamer derives the Supervisor name, labels and annotation for the copy of a
// guest object from one validated cluster identity.
type supervisorNamer struct{ cluster config.ClusterIdentity }

// newSupervisorNamer validates cluster and returns the namer for it.
func newSupervisorNamer(cluster config.ClusterIdentity) (supervisorNamer, error) {
	if err := validateUID("cluster UID", cluster.UID); err != nil {
		return supervisorNamer{}, err
	}
	if errs := validation.IsDNS1123Label(cluster.Namespace); len(errs) > 0 {
		return supervisorNamer{}, fmt.Errorf("cluster Namespace %q is not a DNS-1123 label: %s",
			cluster.Namespace, strings.Join(errs, "; "))
	}
	return supervisorNamer{cluster: cluster}, nil
}

// name returns the Supervisor object name for a guest object. Changing the format
// orphans existing copies and their buckets.
func (n supervisorNamer) name(guestUID types.UID) (string, error) {
	// A zero-value namer would otherwise produce a name with no cluster UID.
	if err := validateUID("cluster UID", n.cluster.UID); err != nil {
		return "", err
	}
	if err := validateUID("guest UID", guestUID); err != nil {
		return "", err
	}
	return string(n.cluster.UID) + "-" + string(guestUID), nil
}

// errAccessSecretName reports a guest access Secret name that does not make a valid
// Supervisor Secret name.
var errAccessSecretName = errors.New("the Supervisor access Secret name is not valid")

// accessSecretName returns the Supervisor Secret name for the access Secret that a guest
// BucketAccess entry names: the cluster UID, the guest namespace and the guest name.
// Namespaces can reuse a guest name, so the namespace keeps their Secrets apart. A period
// separates the namespace from the guest name because a namespace cannot contain one and a
// Secret name can, so no two (namespace, name) pairs give the same Supervisor name.
func (n supervisorNamer) accessSecretName(guestNamespace, guestName string) (string, error) {
	if err := validateUID("cluster UID", n.cluster.UID); err != nil {
		return "", err
	}
	name := string(n.cluster.UID) + "-" + guestNamespace + "." + guestName
	if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
		return "", fmt.Errorf("%w: %s", errAccessSecretName, strings.Join(errs, "; "))
	}
	return name, nil
}

// objectMeta returns the metadata for guest's copy in the hosting namespace. It
// sets no owner references, and records the guest name as an annotation because
// it can exceed the label value limit.
func (n supervisorNamer) objectMeta(guest metav1.Object) (metav1.ObjectMeta, error) {
	if isNilObject(guest) {
		return metav1.ObjectMeta{}, errors.New("guest object must not be nil")
	}
	name, err := n.name(guest.GetUID())
	if err != nil {
		return metav1.ObjectMeta{}, err
	}
	return metav1.ObjectMeta{
		Name:      name,
		Namespace: n.cluster.Namespace,
		Labels: map[string]string{
			labelClusterUID:     string(n.cluster.UID),
			labelGuestNamespace: guest.GetNamespace(),
		},
		Annotations: map[string]string{annotationGuestName: guest.GetName()},
	}, nil
}

// isNilObject reports whether obj is nil or wraps a nil pointer.
func isNilObject(obj metav1.Object) bool {
	if obj == nil {
		return true
	}
	v := reflect.ValueOf(obj)
	return v.Kind() == reflect.Pointer && v.IsNil()
}

// validateUID returns an error naming field unless uid is a lowercase canonical UUID.
func validateUID(field string, uid types.UID) error {
	if !config.IsCanonicalUID(uid) {
		return fmt.Errorf("%s %q is not a lowercase canonical UUID", field, uid)
	}
	return nil
}
