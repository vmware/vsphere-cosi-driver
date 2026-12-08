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

package guest

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"unicode"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"

	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/guest/config"
)

const (
	// Changing the cluster-uid label key breaks the WCP Secret grant.
	labelClusterUID     = "cosi.vsphere.vmware.com/cluster-uid"
	labelGuestNamespace = "cosi.vsphere.vmware.com/guest-namespace"
	annotationGuestName = "cosi.vsphere.vmware.com/guest-name"
)

var canonicalUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

type pvNamer struct{ cluster config.ClusterIdentity }

// newPVNamer returns a namer for the pv objects owned by cluster. It returns an
// error if any identity field is empty or malformed.
//
// Warning: a well-formed UID that is not the Cluster's own passes this check.
// The Supervisor garbage collector then deletes every pv object, and with a
// Delete class, its bucket.
func newPVNamer(cluster config.ClusterIdentity) (pvNamer, error) {
	if err := validateUID("cluster UID", cluster.UID); err != nil {
		return pvNamer{}, err
	}
	for _, f := range []struct{ field, value string }{
		{"cluster APIVersion", cluster.APIVersion},
		{"cluster Kind", cluster.Kind},
		{"cluster Namespace", cluster.Namespace},
		{"cluster Name", cluster.Name},
	} {
		if f.value == "" {
			return pvNamer{}, fmt.Errorf("%s must not be empty", f.field)
		}
	}
	if errs := validation.IsDNS1123Label(cluster.Namespace); len(errs) > 0 {
		return pvNamer{}, fmt.Errorf("cluster Namespace %q is not a DNS-1123 label: %s",
			cluster.Namespace, strings.Join(errs, "; "))
	}
	if errs := validation.IsDNS1123Subdomain(cluster.Name); len(errs) > 0 {
		return pvNamer{}, fmt.Errorf("cluster Name %q is not a DNS-1123 subdomain: %s",
			cluster.Name, strings.Join(errs, "; "))
	}
	if gv, err := schema.ParseGroupVersion(cluster.APIVersion); err != nil || gv.Version == "" {
		return pvNamer{}, fmt.Errorf("cluster APIVersion %q is not a group/version with a non-empty version",
			cluster.APIVersion)
	}
	if strings.ContainsFunc(cluster.Kind, unicode.IsSpace) {
		return pvNamer{}, fmt.Errorf("cluster Kind %q must not contain whitespace", cluster.Kind)
	}
	return pvNamer{cluster: cluster}, nil
}

// name returns the pv object name for a guest object. The full guest UID makes
// it unique; the cluster UID is cut to 26 characters so the name fits in 63.
//
// Warning: changing the format orphans existing pv CRs and their buckets. After
// an upgrade the controller derives a different name and no longer finds them.
func (n pvNamer) name(guestUID types.UID) (string, error) {
	// Rejects a pvNamer not built by newPVNamer before the slice below.
	if err := validateUID("cluster UID", n.cluster.UID); err != nil {
		return "", err
	}
	if err := validateUID("guest UID", guestUID); err != nil {
		return "", err
	}
	const clusterUIDPrefixLen = 26
	return string(n.cluster.UID)[:clusterUIDPrefixLen] + "-" + string(guestUID), nil
}

// objectMeta returns the metadata for guest's pv copy in the hosting namespace.
// Only the guest's UID, namespace and name carry over. A copied guest owner
// reference would name a UID the Supervisor does not have, and its garbage
// collector would delete the copy. The guest name goes in an annotation because
// it can exceed the 63-character label value limit.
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
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: n.cluster.APIVersion,
			Kind:       n.cluster.Kind,
			Name:       n.cluster.Name,
			UID:        n.cluster.UID,
		}},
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
