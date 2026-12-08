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
	"fmt"
	"math/rand/v2"
	"reflect"
	"strconv"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"

	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/guest/config"
)

const (
	testClusterUID = "dbed97f6-3291-4a28-a0cc-7c3f0203478b"
	testGuestUID   = "6ba73191-774c-4c22-8522-887e5d16da7c"
)

// validIdentity returns a fully populated cluster identity.
func validIdentity() config.ClusterIdentity {
	return config.ClusterIdentity{
		APIVersion: "cluster.x-k8s.io/v1beta1",
		Kind:       "Cluster",
		Namespace:  "sv-ns",
		Name:       "guest-cluster",
		UID:        testClusterUID,
	}
}

// invalidUIDs are inputs that are not lowercase canonical UUIDs.
var invalidUIDs = map[string]string{
	"empty UID":               "",
	"UID one character short": testClusterUID[:35],
	"UID shorter than the 26-character name prefix": testClusterUID[:25],
	"uppercase hex UID":                             strings.ToUpper(testClusterUID),
	"hex digits without hyphens":                    strings.ReplaceAll(testClusterUID, "-", ""),
	"braced UID":                                    "{" + testClusterUID + "}",
	"urn prefixed UID":                              "urn:uuid:" + testClusterUID,
	"non-hex character in UID":                      "gbed97f6-3291-4a28-a0cc-7c3f0203478b",
	"UID with trailing character":                   testClusterUID + "0",
}

// mustNamer returns a namer for validIdentity, failing the test on error.
func mustNamer(t *testing.T) pvNamer {
	t.Helper()
	n, err := newPVNamer(validIdentity())
	if err != nil {
		t.Fatalf("newPVNamer: %v", err)
	}
	return n
}

// wantErrContains fails the test unless err mentions every substring.
func wantErrContains(t *testing.T, err error, subs ...string) {
	t.Helper()
	for _, sub := range subs {
		if !strings.Contains(err.Error(), sub) {
			t.Errorf("error %q does not contain %q", err, sub)
		}
	}
}

// randomUID returns a lowercase canonical UUID drawn from r.
func randomUID(r *rand.Rand) types.UID {
	return types.UID(fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		r.Uint32(), r.Uint32()&0xffff, r.Uint32()&0xffff, r.Uint32()&0xffff, r.Uint64()&0xffffffffffff))
}

func TestNewPVNamerRejectsInvalidClusterUID(t *testing.T) {
	for name, uid := range invalidUIDs {
		t.Run(name, func(t *testing.T) {
			id := validIdentity()
			id.UID = types.UID(uid)
			_, err := newPVNamer(id)
			if err == nil {
				t.Fatalf("newPVNamer with cluster UID %q: want error", uid)
			}
			wantErrContains(t, err, "cluster UID", strconv.Quote(uid))
		})
	}
}

func TestNewPVNamerRejectsEmptyField(t *testing.T) {
	cases := map[string]struct {
		mutate func(*config.ClusterIdentity)
		label  string
	}{
		"empty APIVersion": {func(c *config.ClusterIdentity) { c.APIVersion = "" }, "cluster APIVersion"},
		"empty Kind":       {func(c *config.ClusterIdentity) { c.Kind = "" }, "cluster Kind"},
		"empty Namespace":  {func(c *config.ClusterIdentity) { c.Namespace = "" }, "cluster Namespace"},
		"empty Name":       {func(c *config.ClusterIdentity) { c.Name = "" }, "cluster Name"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			id := validIdentity()
			tc.mutate(&id)
			_, err := newPVNamer(id)
			if err == nil {
				t.Fatalf("newPVNamer(%s): want error", name)
			}
			wantErrContains(t, err, tc.label)
		})
	}
}

func TestNewPVNamerValidatesFieldFormat(t *testing.T) {
	setNamespace := func(c *config.ClusterIdentity, v string) { c.Namespace = v }
	setName := func(c *config.ClusterIdentity, v string) { c.Name = v }
	setAPIVersion := func(c *config.ClusterIdentity, v string) { c.APIVersion = v }
	setKind := func(c *config.ClusterIdentity, v string) { c.Kind = v }
	cases := map[string]struct {
		set   func(*config.ClusterIdentity, string)
		value string
		label string // field label the error must name; empty when value is valid
	}{
		"namespace at the 63-character limit":   {setNamespace, strings.Repeat("a", 63), ""},
		"namespace over the 63-character limit": {setNamespace, strings.Repeat("a", 64), "cluster Namespace"},
		"uppercase namespace":                   {setNamespace, "SV-NS", "cluster Namespace"},
		"namespace with trailing space":         {setNamespace, "sv-ns ", "cluster Namespace"},
		"dotted namespace":                      {setNamespace, "sv.ns", "cluster Namespace"},
		"dotted name":                           {setName, "guest.cluster", ""},
		"name at the 253-character limit":       {setName, strings.Repeat("a", 253), ""},
		"name over the 253-character limit":     {setName, strings.Repeat("a", 254), "cluster Name"},
		"uppercase name":                        {setName, "Guest-Cluster", "cluster Name"},
		"name with trailing space":              {setName, "guest-cluster ", "cluster Name"},
		"core group apiVersion":                 {setAPIVersion, "v1", ""},
		"apiVersion with two slashes":           {setAPIVersion, "a/b/c", "cluster APIVersion"},
		"apiVersion with an empty version":      {setAPIVersion, "cluster.x-k8s.io/", "cluster APIVersion"},
		"apiVersion of a single slash":          {setAPIVersion, "/", "cluster APIVersion"},
		"all-caps kind":                         {setKind, "CLUSTER", ""},
		"kind with trailing space":              {setKind, "Cluster ", "cluster Kind"},
		"kind with an inner space":              {setKind, "Tanzu Cluster", "cluster Kind"},
		"kind with a tab":                       {setKind, "Cluster\t", "cluster Kind"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// Setup
			id := validIdentity()
			tc.set(&id, tc.value)

			// Act
			_, err := newPVNamer(id)

			// Validate
			if tc.label == "" {
				if err != nil {
					t.Fatalf("newPVNamer with %q: %v", tc.value, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("newPVNamer with %q: want error", tc.value)
			}
			wantErrContains(t, err, tc.label, strconv.Quote(tc.value))
		})
	}
}

func TestPVNamerName(t *testing.T) {
	got, err := mustNamer(t).name(testGuestUID)
	if err != nil {
		t.Fatalf("name: %v", err)
	}
	want := "dbed97f6-3291-4a28-a0cc-7c-6ba73191-774c-4c22-8522-887e5d16da7c"
	if got != want {
		t.Errorf("name = %q, want %q", got, want)
	}
	if len(got) != 63 {
		t.Errorf("len(name) = %d, want 63", len(got))
	}
}

func TestPVNamerNameRejectsInvalidGuestUID(t *testing.T) {
	for name, uid := range invalidUIDs {
		t.Run(name, func(t *testing.T) {
			_, err := mustNamer(t).name(types.UID(uid))
			if err == nil {
				t.Fatalf("name(%q): want error", uid)
			}
			wantErrContains(t, err, "guest UID", strconv.Quote(uid))
		})
	}
}

func TestPVNamerNameIsValidLabelForManyUIDs(t *testing.T) {
	// Setup
	const zeroUID = "00000000-0000-0000-0000-000000000000"
	r := rand.New(rand.NewPCG(1, 2))
	pairs := [][2]types.UID{{zeroUID, zeroUID}}
	for range 200 {
		pairs = append(pairs, [2]types.UID{randomUID(r), randomUID(r)})
	}
	isLowerAlnum := func(c byte) bool { return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' }

	for _, p := range pairs {
		id := validIdentity()
		id.UID = p[0]
		n, err := newPVNamer(id)
		if err != nil {
			t.Fatalf("newPVNamer with cluster UID %q: %v", p[0], err)
		}

		// Act
		got, err := n.name(p[1])

		// Validate
		if err != nil {
			t.Fatalf("name(%q) under cluster %q: %v", p[1], p[0], err)
		}
		if len(got) != 63 {
			t.Errorf("name %q has length %d, want 63", got, len(got))
		}
		if errs := validation.IsDNS1123Label(got); len(errs) > 0 {
			t.Errorf("name %q is not a DNS-1123 label: %v", got, errs)
		}
		if strings.Contains(got, "--") {
			t.Errorf("name %q contains a double hyphen", got)
		}
		if !isLowerAlnum(got[0]) || !isLowerAlnum(got[len(got)-1]) {
			t.Errorf("name %q does not start and end with an alphanumeric character", got)
		}
	}
}

func TestPVNamerNameIsDeterministic(t *testing.T) {
	// Setup
	first, second := mustNamer(t), mustNamer(t)

	// Act
	a, errA := first.name(testGuestUID)
	b, errB := second.name(testGuestUID)

	// Validate
	if errA != nil || errB != nil {
		t.Fatalf("name errors: %v, %v", errA, errB)
	}
	if a != b {
		t.Errorf("same identity and guest UID gave %q and %q", a, b)
	}
}

func TestPVNamerNameIsUniquePerGuestUID(t *testing.T) {
	// Setup
	n := mustNamer(t)
	otherGuestUID := types.UID("6ba73191-774c-4c22-8522-887e5d16da7d")

	// Act
	a, errA := n.name(testGuestUID)
	b, errB := n.name(otherGuestUID)

	// Validate
	if errA != nil || errB != nil {
		t.Fatalf("name errors: %v, %v", errA, errB)
	}
	if a == b {
		t.Errorf("guest UIDs %q and %q both gave %q", testGuestUID, otherGuestUID, a)
	}
}

func TestPVNamerObjectMeta(t *testing.T) {
	// Setup
	longName := strings.Repeat("a", 253)
	yes := true
	guest := &metav1.ObjectMeta{
		Name:            longName,
		GenerateName:    "gen-",
		Namespace:       "guest-ns",
		UID:             testGuestUID,
		ResourceVersion: "42",
		Labels: map[string]string{
			"app":                                 "x",
			"cosi.vsphere.vmware.com/cluster-uid": "guest-label-cluster",
			"cosi.vsphere.vmware.com/guest-namespace": "guest-label-ns",
		},
		Annotations: map[string]string{
			"note":                               "y",
			"cosi.vsphere.vmware.com/guest-name": "guest-annotation-name",
		},
		Finalizers: []string{"example.com/finalizer"},
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "v1", Kind: "Other", Name: "other", UID: "guest-owner-uid",
			Controller: &yes, BlockOwnerDeletion: &yes,
		}},
	}
	want := metav1.ObjectMeta{
		Name:      "dbed97f6-3291-4a28-a0cc-7c-6ba73191-774c-4c22-8522-887e5d16da7c",
		Namespace: "sv-ns",
		Labels: map[string]string{
			"cosi.vsphere.vmware.com/cluster-uid":     "dbed97f6-3291-4a28-a0cc-7c3f0203478b",
			"cosi.vsphere.vmware.com/guest-namespace": "guest-ns",
		},
		Annotations: map[string]string{"cosi.vsphere.vmware.com/guest-name": longName},
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "cluster.x-k8s.io/v1beta1",
			Kind:       "Cluster",
			Name:       "guest-cluster",
			UID:        "dbed97f6-3291-4a28-a0cc-7c3f0203478b",
		}},
	}

	// Act
	got, err := mustNamer(t).objectMeta(guest)
	if err != nil {
		t.Fatalf("objectMeta: %v", err)
	}

	// Validate
	if !reflect.DeepEqual(got, want) {
		t.Errorf("objectMeta = %+v, want %+v", got, want)
	}
}

func TestPVNamerObjectMetaRejectsInvalidGuestUID(t *testing.T) {
	for name, uid := range invalidUIDs {
		t.Run(name, func(t *testing.T) {
			_, err := mustNamer(t).objectMeta(&metav1.ObjectMeta{UID: types.UID(uid)})
			if err == nil {
				t.Fatalf("objectMeta with guest UID %q: want error", uid)
			}
			wantErrContains(t, err, "guest UID", strconv.Quote(uid))
		})
	}
}

func TestPVNamerObjectMetaReturnsIndependentMetadata(t *testing.T) {
	// Setup
	n := mustNamer(t)
	guest := &metav1.ObjectMeta{Name: "claim", Namespace: "guest-ns", UID: testGuestUID}
	first, err := n.objectMeta(guest)
	if err != nil {
		t.Fatalf("objectMeta: %v", err)
	}
	first.Labels["cosi.vsphere.vmware.com/cluster-uid"] = "tampered"
	first.Labels["extra"] = "added"
	delete(first.Labels, "cosi.vsphere.vmware.com/guest-namespace")
	first.Annotations["cosi.vsphere.vmware.com/guest-name"] = "tampered"
	first.OwnerReferences[0].UID = "tampered"

	// Act
	second, err := n.objectMeta(guest)

	// Validate
	if err != nil {
		t.Fatalf("objectMeta: %v", err)
	}
	wantLabels := map[string]string{
		"cosi.vsphere.vmware.com/cluster-uid":     "dbed97f6-3291-4a28-a0cc-7c3f0203478b",
		"cosi.vsphere.vmware.com/guest-namespace": "guest-ns",
	}
	if !reflect.DeepEqual(second.Labels, wantLabels) {
		t.Errorf("labels = %v, want %v", second.Labels, wantLabels)
	}
	wantAnnotations := map[string]string{"cosi.vsphere.vmware.com/guest-name": "claim"}
	if !reflect.DeepEqual(second.Annotations, wantAnnotations) {
		t.Errorf("annotations = %v, want %v", second.Annotations, wantAnnotations)
	}
	if len(second.OwnerReferences) != 1 || second.OwnerReferences[0].UID != "dbed97f6-3291-4a28-a0cc-7c3f0203478b" {
		t.Errorf("owner references = %+v, want one with the cluster UID", second.OwnerReferences)
	}
}

func TestPVNamerObjectMetaRejectsNilGuest(t *testing.T) {
	cases := map[string]metav1.Object{
		"nil interface":                nil,
		"typed-nil ObjectMeta pointer": (*metav1.ObjectMeta)(nil),
	}
	for name, guest := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := mustNamer(t).objectMeta(guest)
			if err == nil {
				t.Fatal("objectMeta with a nil guest: want error")
			}
			wantErrContains(t, err, "guest object")
		})
	}
}

func TestZeroValuePVNamerReturnsErrors(t *testing.T) {
	var n pvNamer
	if _, err := n.name(testGuestUID); err == nil {
		t.Error("name on a zero-value pvNamer: want error")
	} else {
		wantErrContains(t, err, "cluster UID")
	}
	if _, err := n.objectMeta(&metav1.ObjectMeta{UID: testGuestUID}); err == nil {
		t.Error("objectMeta on a zero-value pvNamer: want error")
	} else {
		wantErrContains(t, err, "cluster UID")
	}
}
