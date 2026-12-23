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
	"regexp"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"

	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/vks/config"
)

const (
	// The labels and the annotation record which guest cluster, namespace and object a Supervisor copy
	// belongs to, for the Supervisor administrator; the driver finds copies by name. Change the cluster-uid
	// key only by expand-contract: a direct rename leaves existing copies under the old key.
	labelClusterUID     = "cosi.vsphere.vmware.com/cluster-uid"
	labelGuestNamespace = "cosi.vsphere.vmware.com/guest-namespace"
	annotationGuestName = "cosi.vsphere.vmware.com/guest-name"
)

var canonicalUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// pvNamer derives the Supervisor name, labels and annotation for the copy of a
// guest object from one validated cluster identity.
type pvNamer struct{ cluster config.ClusterIdentity }

// newPVNamer validates cluster and returns the namer for it.
func newPVNamer(cluster config.ClusterIdentity) (pvNamer, error) {
	if err := validateUID("cluster UID", cluster.UID); err != nil {
		return pvNamer{}, err
	}
	if errs := validation.IsDNS1123Label(cluster.Namespace); len(errs) > 0 {
		return pvNamer{}, fmt.Errorf("cluster Namespace %q is not a DNS-1123 label: %s",
			cluster.Namespace, strings.Join(errs, "; "))
	}
	return pvNamer{cluster: cluster}, nil
}

// name returns the pv object name for a guest object. The 73-character result is
// within the 253-character limit for object names.
//
// Warning: changing the format orphans existing pv CRs and their buckets.
func (n pvNamer) name(guestUID types.UID) (string, error) {
	// A zero-value namer would otherwise produce a name with no cluster UID.
	if err := validateUID("cluster UID", n.cluster.UID); err != nil {
		return "", err
	}
	if err := validateUID("guest UID", guestUID); err != nil {
		return "", err
	}
	return string(n.cluster.UID) + "-" + string(guestUID), nil
}

// objectMeta returns the metadata for guest's pv copy in the hosting namespace.
// The copy has no owner references: a copied guest owner reference would name
// a UID the Supervisor does not have, and its garbage collector would delete
// the copy. The guest name goes in an annotation because it can exceed the
// 63-character label value limit.
func (n pvNamer) objectMeta(guest metav1.Object) (metav1.ObjectMeta, error) {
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

// isNilObject reports whether obj is a nil interface or wraps a nil pointer,
// which a plain nil comparison misses.
func isNilObject(obj metav1.Object) bool {
	if obj == nil {
		return true
	}
	v := reflect.ValueOf(obj)
	return v.Kind() == reflect.Pointer && v.IsNil()
}

// validateUID returns an error naming field unless uid is a lowercase canonical
// UUID, the form the API server assigns to every object.
func validateUID(field string, uid types.UID) error {
	if !canonicalUID.MatchString(string(uid)) {
		return fmt.Errorf("%s %q is not a lowercase canonical UUID", field, uid)
	}
	return nil
}
