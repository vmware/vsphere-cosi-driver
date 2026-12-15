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
	"maps"
	"reflect"
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cosiv1alpha2 "sigs.k8s.io/container-object-storage-interface/client/apis/objectstorage/v1alpha2"
)

// specFieldsCopied lists the BucketClaimSpec fields pvBucketClaim copies, and
// specFieldsRejected maps each field it refuses to a guest spec that sets it and
// the error expected. Together they cover every field: a field added upstream
// fails TestBucketClaimSpecFieldsClassified until it is classified here.
var (
	specFieldsCopied   = []string{"BucketClassName", "Protocols"}
	specFieldsRejected = map[string]struct {
		mutate  func(*cosiv1alpha2.BucketClaimSpec)
		wantErr error
	}{
		"ExistingBucketName": {
			mutate: func(s *cosiv1alpha2.BucketClaimSpec) {
				s.BucketClassName = ""
				s.ExistingBucketName = "existing"
			},
			wantErr: errExistingBucketName,
		},
	}
)

// guestClaim returns a guest claim with metadata the pv copy must not inherit.
func guestClaim() *cosiv1alpha2.BucketClaim {
	return &cosiv1alpha2.BucketClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "claim",
			Namespace:   "team-a",
			UID:         testGuestUID,
			Labels:      map[string]string{"guest": "label"},
			Annotations: map[string]string{"guest": "annotation"},
			Finalizers:  []string{"guest/finalizer"},
			OwnerReferences: []metav1.OwnerReference{
				{APIVersion: "v1", Kind: "ConfigMap", Name: "owner", UID: "guest-owner"},
			},
		},
		Spec: cosiv1alpha2.BucketClaimSpec{
			BucketClassName: "class",
			Protocols:       []cosiv1alpha2.ObjectProtocol{cosiv1alpha2.ObjectProtocolS3},
		},
	}
}

// TestPVBucketClaim runs pvBucketClaim over spec, metadata and error cases.
func TestPVBucketClaim(t *testing.T) {
	tests := []struct {
		name       string
		guest      func() *cosiv1alpha2.BucketClaim
		wantErr    error
		wantErrSub string
		wantSpec   cosiv1alpha2.BucketClaimSpec
	}{
		{
			name:  "allow-listed spec fields are copied",
			guest: guestClaim,
			wantSpec: cosiv1alpha2.BucketClaimSpec{
				BucketClassName: "class",
				Protocols:       []cosiv1alpha2.ObjectProtocol{cosiv1alpha2.ObjectProtocolS3},
			},
		},
		{
			name: "claim without protocols",
			guest: func() *cosiv1alpha2.BucketClaim {
				c := guestClaim()
				c.Spec.Protocols = nil
				return c
			},
			wantSpec: cosiv1alpha2.BucketClaimSpec{BucketClassName: "class"},
		},
		{
			name: "existingBucketName with no class is rejected",
			guest: func() *cosiv1alpha2.BucketClaim {
				c := guestClaim()
				c.Spec.BucketClassName = ""
				c.Spec.ExistingBucketName = "existing"
				return c
			},
			wantErr: errExistingBucketName,
		},
		{
			name: "existingBucketName is rejected before the guest UID is validated",
			guest: func() *cosiv1alpha2.BucketClaim {
				c := guestClaim()
				c.UID = "not-a-uid"
				c.Spec.BucketClassName = ""
				c.Spec.ExistingBucketName = "existing"
				return c
			},
			wantErr: errExistingBucketName,
		},
		{
			name:       "invalid guest UID",
			guest:      func() *cosiv1alpha2.BucketClaim { c := guestClaim(); c.UID = "not-a-uid"; return c },
			wantErrSub: "guest UID",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := mustNamer(t)
			guest := tt.guest()
			guestBefore := guest.DeepCopy()

			got, err := n.pvBucketClaim(guest)

			if tt.wantErr != nil || tt.wantErrSub != "" {
				if err == nil {
					t.Fatalf("error = nil, want %v %q", tt.wantErr, tt.wantErrSub)
				}
				if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
					t.Errorf("error = %v, want %v", err, tt.wantErr)
				}
				if tt.wantErrSub != "" {
					wantErrContains(t, err, tt.wantErrSub)
				}
				if got != nil {
					t.Errorf("claim = %+v, want nil on error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("pvBucketClaim: %v", err)
			}
			wantMeta, err := n.objectMeta(guest)
			if err != nil {
				t.Fatalf("objectMeta: %v", err)
			}
			if !reflect.DeepEqual(got.ObjectMeta, wantMeta) {
				t.Errorf("ObjectMeta = %+v, want namer output %+v", got.ObjectMeta, wantMeta)
			}
			if len(got.Finalizers) != 0 || len(got.OwnerReferences) != 0 {
				t.Errorf("finalizers %v and ownerReferences %v must be empty", got.Finalizers, got.OwnerReferences)
			}
			if !reflect.DeepEqual(got.Spec, tt.wantSpec) {
				t.Errorf("Spec = %+v, want %+v", got.Spec, tt.wantSpec)
			}
			if !reflect.DeepEqual(got.Status, cosiv1alpha2.BucketClaimStatus{}) {
				t.Errorf("Status = %+v, want empty", got.Status)
			}
			if len(got.Spec.Protocols) > 0 {
				got.Spec.Protocols[0] = cosiv1alpha2.ObjectProtocolGcs
			}
			if !reflect.DeepEqual(guest, guestBefore) {
				t.Errorf("guest changed by mutating the result: %+v, want %+v", guest, guestBefore)
			}
		})
	}
}

// TestBucketClaimSpecFieldsClassified fails when upstream adds a spec field that
// pvBucketClaim has not been taught about, checks each copied field is copied,
// and checks each rejected field's guest spec yields its error and no claim.
func TestBucketClaimSpecFieldsClassified(t *testing.T) {
	typ := reflect.TypeFor[cosiv1alpha2.BucketClaimSpec]()
	var fields []string
	for f := range typ.Fields() {
		fields = append(fields, f.Name)
	}
	classified := slices.Concat(specFieldsCopied, slices.Collect(maps.Keys(specFieldsRejected)))
	slices.Sort(fields)
	slices.Sort(classified)
	if !slices.Equal(fields, classified) {
		t.Fatalf("BucketClaimSpec fields %v differ from classified fields %v", fields, classified)
	}

	// Setup: every copied field non-zero, so a dropped field shows as a diff.
	guest := guestClaim()
	got, err := mustNamer(t).pvBucketClaim(guest)
	if err != nil {
		t.Fatalf("pvBucketClaim: %v", err)
	}
	gv, pv := reflect.ValueOf(guest.Spec), reflect.ValueOf(got.Spec)
	for _, name := range specFieldsCopied {
		if gv.FieldByName(name).IsZero() {
			t.Errorf("fixture leaves copied field %s zero", name)
		}
		if !reflect.DeepEqual(gv.FieldByName(name).Interface(), pv.FieldByName(name).Interface()) {
			t.Errorf("field %s not copied", name)
		}
	}
	for name, rej := range specFieldsRejected {
		rejected := guestClaim()
		rej.mutate(&rejected.Spec)
		if reflect.ValueOf(rejected.Spec).FieldByName(name).IsZero() {
			t.Errorf("mutate leaves rejected field %s zero", name)
		}

		got, err := mustNamer(t).pvBucketClaim(rejected)

		if !errors.Is(err, rej.wantErr) || got != nil {
			t.Errorf("rejected field %s: got (%v, %v), want (nil, %v)", name, got, err, rej.wantErr)
		}
	}
}
