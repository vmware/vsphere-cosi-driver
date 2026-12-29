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
	"math/rand/v2"
	"reflect"
	"strconv"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/vks/config"
)

const (
	testClusterUID = "dbed97f6-3291-4a28-a0cc-7c3f0203478b"
	testGuestUID   = "6ba73191-774c-4c22-8522-887e5d16da7c"
)

func validIdentity() config.ClusterIdentity {
	return config.ClusterIdentity{
		Namespace: "sv-ns",
		UID:       testClusterUID,
	}
}

// invalidUIDs are inputs that are not lowercase canonical UUIDs.
var invalidUIDs = map[string]string{
	"empty UID":                   "",
	"UID one character short":     testClusterUID[:35],
	"truncated UID":               testClusterUID[:25],
	"uppercase hex UID":           strings.ToUpper(testClusterUID),
	"hex digits without hyphens":  strings.ReplaceAll(testClusterUID, "-", ""),
	"braced UID":                  "{" + testClusterUID + "}",
	"urn prefixed UID":            "urn:uuid:" + testClusterUID,
	"non-hex character in UID":    "gbed97f6-3291-4a28-a0cc-7c3f0203478b",
	"UID with trailing character": testClusterUID + "0",
}

// mustNamer returns a namer for validIdentity, failing the test on error.
func mustNamer(t *testing.T) supervisorNamer {
	t.Helper()
	n, err := newSupervisorNamer(validIdentity())
	if err != nil {
		t.Fatalf("newSupervisorNamer: %v", err)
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

func TestNewSupervisorNamer(t *testing.T) {
	withUID := func(uid string) config.ClusterIdentity {
		id := validIdentity()
		id.UID = types.UID(uid)
		return id
	}
	withNamespace := func(ns string) config.ClusterIdentity {
		id := validIdentity()
		id.Namespace = ns
		return id
	}
	type testCase struct {
		name     string
		identity config.ClusterIdentity
		wantErr  []string // substrings the error must contain; empty when the identity is valid
	}
	cases := []testCase{
		{name: "valid identity", identity: validIdentity()},
		{name: "namespace at the 63-character limit", identity: withNamespace(strings.Repeat("a", 63))},
		{name: "zero-value identity", identity: config.ClusterIdentity{}, wantErr: []string{"cluster UID"}},
		{name: "empty namespace", identity: withNamespace(""), wantErr: []string{"cluster Namespace", `""`}},
		{name: "namespace over the 63-character limit", identity: withNamespace(strings.Repeat("a", 64)),
			wantErr: []string{"cluster Namespace"}},
		{name: "uppercase namespace", identity: withNamespace("SV-NS"), wantErr: []string{"cluster Namespace", `"SV-NS"`}},
		{name: "namespace with trailing space", identity: withNamespace("sv-ns "),
			wantErr: []string{"cluster Namespace", `"sv-ns "`}},
		{name: "dotted namespace", identity: withNamespace("sv.ns"), wantErr: []string{"cluster Namespace", `"sv.ns"`}},
	}
	for name, uid := range invalidUIDs {
		cases = append(cases, testCase{name: "cluster " + name, identity: withUID(uid),
			wantErr: []string{"cluster UID", strconv.Quote(uid)}})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Act
			_, err := newSupervisorNamer(tc.identity)

			// Validate
			if len(tc.wantErr) == 0 {
				if err != nil {
					t.Fatalf("newSupervisorNamer(%+v): %v", tc.identity, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("newSupervisorNamer(%+v): want error", tc.identity)
			}
			wantErrContains(t, err, tc.wantErr...)
		})
	}
}

func TestSupervisorNamerName(t *testing.T) {
	const otherGuestUID = "6ba73191-774c-4c22-8522-887e5d16da7d"
	cases := []struct {
		name       string
		clusterUID types.UID
		guestUID   types.UID
		want       string
		wantErr    []string // substrings the error must contain; empty on success
	}{
		{name: "cluster UID and guest UID", clusterUID: testClusterUID, guestUID: testGuestUID,
			want: "dbed97f6-3291-4a28-a0cc-7c3f0203478b-6ba73191-774c-4c22-8522-887e5d16da7c"},
		{name: "guest UID differing in the last digit", clusterUID: testClusterUID, guestUID: otherGuestUID,
			want: "dbed97f6-3291-4a28-a0cc-7c3f0203478b-6ba73191-774c-4c22-8522-887e5d16da7d"},
		{name: "cluster UID differing in the last digits", clusterUID: types.UID(testClusterUID[:30] + "ffffff"),
			guestUID: testGuestUID, want: "dbed97f6-3291-4a28-a0cc-7c3f02ffffff-6ba73191-774c-4c22-8522-887e5d16da7c"},
		{name: "zero-value cluster UID", guestUID: testGuestUID, wantErr: []string{"cluster UID"}},
	}
	for name, uid := range invalidUIDs {
		cases = append(cases, struct {
			name       string
			clusterUID types.UID
			guestUID   types.UID
			want       string
			wantErr    []string
		}{name: "guest " + name, clusterUID: testClusterUID, guestUID: types.UID(uid),
			wantErr: []string{"guest UID", strconv.Quote(uid)}})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Setup
			n := supervisorNamer{cluster: config.ClusterIdentity{Namespace: "sv-ns", UID: tc.clusterUID}}

			// Act
			got, err := n.name(tc.guestUID)

			// Validate
			if len(tc.wantErr) > 0 {
				if err == nil {
					t.Fatalf("name(%q): want error", tc.guestUID)
				}
				wantErrContains(t, err, tc.wantErr...)
				return
			}
			if err != nil {
				t.Fatalf("name(%q): %v", tc.guestUID, err)
			}
			if got != tc.want {
				t.Errorf("name(%q) = %q, want %q", tc.guestUID, got, tc.want)
			}
			if len(got) != 73 {
				t.Errorf("len(name) = %d, want 73", len(got))
			}
		})
	}
}

func TestSupervisorNamerNameIsValidObjectNameForManyUIDs(t *testing.T) {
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
		n, err := newSupervisorNamer(id)
		if err != nil {
			t.Fatalf("newSupervisorNamer with cluster UID %q: %v", p[0], err)
		}

		// Act
		got, err := n.name(p[1])

		// Validate
		if err != nil {
			t.Fatalf("name(%q) under cluster %q: %v", p[1], p[0], err)
		}
		if len(got) != 73 {
			t.Errorf("name %q has length %d, want 73", got, len(got))
		}
		if errs := validation.IsDNS1123Subdomain(got); len(errs) > 0 {
			t.Errorf("name %q is not a DNS-1123 subdomain: %v", got, errs)
		}
		if strings.Contains(got, "--") {
			t.Errorf("name %q contains a double hyphen", got)
		}
		if !isLowerAlnum(got[0]) || !isLowerAlnum(got[len(got)-1]) {
			t.Errorf("name %q does not start and end with an alphanumeric character", got)
		}
	}
}

func TestSupervisorNamerObjectMeta(t *testing.T) {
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
		Name:      "dbed97f6-3291-4a28-a0cc-7c3f0203478b-6ba73191-774c-4c22-8522-887e5d16da7c",
		Namespace: "sv-ns",
		Labels: map[string]string{
			"cosi.vsphere.vmware.com/cluster-uid":     "dbed97f6-3291-4a28-a0cc-7c3f0203478b",
			"cosi.vsphere.vmware.com/guest-namespace": "guest-ns",
		},
		Annotations: map[string]string{"cosi.vsphere.vmware.com/guest-name": longName},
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

func TestSupervisorNamerObjectMetaReturnsIndependentMetadata(t *testing.T) {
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
}

func TestSupervisorNamerObjectMetaErrors(t *testing.T) {
	cases := []struct {
		name    string
		namer   supervisorNamer
		guest   metav1.Object
		wantErr []string
	}{
		{name: "nil interface guest", namer: mustNamer(t), guest: nil, wantErr: []string{"guest object"}},
		{name: "typed-nil ObjectMeta pointer guest", namer: mustNamer(t), guest: (*metav1.ObjectMeta)(nil),
			wantErr: []string{"guest object"}},
		{name: "zero-value namer", namer: supervisorNamer{}, guest: &metav1.ObjectMeta{UID: testGuestUID},
			wantErr: []string{"cluster UID"}},
		{name: "invalid guest UID", namer: mustNamer(t), guest: &metav1.ObjectMeta{UID: "not-a-uid"},
			wantErr: []string{"guest UID", `"not-a-uid"`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Act
			_, err := tc.namer.objectMeta(tc.guest)

			// Validate
			if err == nil {
				t.Fatal("objectMeta: want error")
			}
			wantErrContains(t, err, tc.wantErr...)
		})
	}
}

func TestAccessSecretName(t *testing.T) {
	namer, err := newSupervisorNamer(config.ClusterIdentity{Namespace: "hosting", UID: testClusterUID})
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name      string
		namespace string
		secret    string
		want      string
		wantErr   bool
	}{
		{"prefixes the cluster UID and the namespace", "app", "keys", testClusterUID + "-app.keys", false},
		{"keeps periods and hyphens", "my-app", "keys.v1", testClusterUID + "-my-app.keys.v1", false},
		{"the same name in another namespace differs", "billing", "keys", testClusterUID + "-billing.keys", false},
		{"a hyphenated namespace and a hyphenated name do not collide with a shorter namespace", "a-b", "c", testClusterUID + "-a-b.c", false},
		{"a shorter namespace with a longer name", "a", "b-c", testClusterUID + "-a.b-c", false},
		{"is too long", "app", strings.Repeat("a", 253), "", true},
		{"is not a name", "app", "Keys", "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := namer.accessSecretName(tc.namespace, tc.secret)
			if tc.wantErr {
				if !errors.Is(err, errAccessSecretName) {
					t.Fatalf("error = %v, want errAccessSecretName", err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("name = %q, err = %v, want %q", got, err, tc.want)
			}
		})
	}
	if _, err := (supervisorNamer{}).accessSecretName("app", "keys"); err == nil {
		t.Fatal("a namer without a cluster UID must not name a Secret")
	}
}
