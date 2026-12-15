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
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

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

// cond returns a condition of the given type with fixed fields.
func cond(typ string) metav1.Condition {
	return metav1.Condition{
		Type: typ, Status: metav1.ConditionTrue, Reason: "Ok",
		LastTransitionTime: metav1.NewTime(time.Unix(1700000000, 0)),
	}
}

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

// TestGuestClaimStatus runs guestClaimStatus over the BucketClaim status CEL
// rules a status copy could violate, plus the boundBucketName and error mappings.
func TestGuestClaimStatus(t *testing.T) {
	s3 := []cosiv1alpha2.ObjectProtocol{cosiv1alpha2.ObjectProtocolS3}
	errTime := metav1.NewTime(time.Unix(1700000000, 0))
	tests := []struct {
		name       string
		guest      cosiv1alpha2.BucketClaimStatus
		pv         cosiv1alpha2.BucketClaimStatus
		want       cosiv1alpha2.BucketClaimStatus
		wantBucket string
	}{
		{
			name:       "pv bound name is returned for the annotation and guest boundBucketName stays empty",
			pv:         cosiv1alpha2.BucketClaimStatus{BoundBucketName: "sv-bucket", ReadyToUse: ptr.To(true)},
			want:       cosiv1alpha2.BucketClaimStatus{ReadyToUse: ptr.To(true)},
			wantBucket: "sv-bucket",
		},
		{
			name:  "CEL boundBucketName immutable once set: existing guest value is kept",
			guest: cosiv1alpha2.BucketClaimStatus{BoundBucketName: "already-set"},
			pv:    cosiv1alpha2.BucketClaimStatus{BoundBucketName: "sv-bucket"},
			want:  cosiv1alpha2.BucketClaimStatus{BoundBucketName: "already-set", ReadyToUse: ptr.To(false)},

			wantBucket: "sv-bucket",
		},
		{
			name:  "CEL boundBucketName cannot be removed once set: pv without a bound name keeps guest value",
			guest: cosiv1alpha2.BucketClaimStatus{BoundBucketName: "already-set"},
			want:  cosiv1alpha2.BucketClaimStatus{BoundBucketName: "already-set", ReadyToUse: ptr.To(false)},
		},
		{
			name:  "CEL protocols cannot be removed once set: pv without protocols keeps guest protocols",
			guest: cosiv1alpha2.BucketClaimStatus{Protocols: s3},
			want:  cosiv1alpha2.BucketClaimStatus{Protocols: s3, ReadyToUse: ptr.To(false)},
		},
		{
			name: "pv protocols replace guest protocols",
			guest: cosiv1alpha2.BucketClaimStatus{
				Protocols: s3,
			},
			pv: cosiv1alpha2.BucketClaimStatus{
				Protocols: []cosiv1alpha2.ObjectProtocol{cosiv1alpha2.ObjectProtocolS3, cosiv1alpha2.ObjectProtocolGcs},
			},
			want: cosiv1alpha2.BucketClaimStatus{
				Protocols:  []cosiv1alpha2.ObjectProtocol{cosiv1alpha2.ObjectProtocolS3, cosiv1alpha2.ObjectProtocolGcs},
				ReadyToUse: ptr.To(false),
			},
		},
		{
			name: "condition types outside the guest enum (Supervisor CRD at another version) are dropped",
			pv: cosiv1alpha2.BucketClaimStatus{Conditions: []metav1.Condition{
				cond("Ready"),
				cond(cosiv1alpha2.ProvisionedConditionType),
				cond(cosiv1alpha2.ProvisionFailedConditionType),
			}},
			want: cosiv1alpha2.BucketClaimStatus{ReadyToUse: ptr.To(false), Conditions: []metav1.Condition{
				cond(cosiv1alpha2.ProvisionedConditionType),
				cond(cosiv1alpha2.ProvisionFailedConditionType),
			}},
		},
		{
			name: "pv error is copied",
			pv: cosiv1alpha2.BucketClaimStatus{
				Error: &cosiv1alpha2.TimestampedError{Time: &errTime, Message: ptr.To("rejected")},
			},
			want: cosiv1alpha2.BucketClaimStatus{
				ReadyToUse: ptr.To(false),
				Error:      &cosiv1alpha2.TimestampedError{Time: &errTime, Message: ptr.To("rejected")},
			},
		},
		{
			name:  "pv without error clears a guest error",
			guest: cosiv1alpha2.BucketClaimStatus{Error: &cosiv1alpha2.TimestampedError{Message: ptr.To("old")}},
			want:  cosiv1alpha2.BucketClaimStatus{ReadyToUse: ptr.To(false)},
		},
		{
			name:  "schema readyToUse required: emptied pv status reports false, not the guest's stale true",
			guest: cosiv1alpha2.BucketClaimStatus{ReadyToUse: ptr.To(true), Protocols: s3},
			want:  cosiv1alpha2.BucketClaimStatus{ReadyToUse: ptr.To(false), Protocols: s3},
		},
		{
			name:  "pv not ready overrides a stale guest ready",
			guest: cosiv1alpha2.BucketClaimStatus{ReadyToUse: ptr.To(true)},
			pv:    cosiv1alpha2.BucketClaimStatus{ReadyToUse: ptr.To(false)},
			want:  cosiv1alpha2.BucketClaimStatus{ReadyToUse: ptr.To(false)},
		},
		{
			name: "empty pv status",
			want: cosiv1alpha2.BucketClaimStatus{ReadyToUse: ptr.To(false)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, bucket := guestClaimStatus(tt.guest, tt.pv)

			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("status = %+v, want %+v", got, tt.want)
			}
			if bucket != tt.wantBucket {
				t.Errorf("bucket name = %q, want %q", bucket, tt.wantBucket)
			}
		})
	}
}

// TestGuestClaimStatusDoesNotAlias checks that guestClaimStatus leaves both inputs
// unchanged and that mutating the result changes neither.
func TestGuestClaimStatusDoesNotAlias(t *testing.T) {
	s3 := []cosiv1alpha2.ObjectProtocol{cosiv1alpha2.ObjectProtocolS3}
	tests := []struct {
		name  string
		guest cosiv1alpha2.BucketClaimStatus
		pv    cosiv1alpha2.BucketClaimStatus
	}{
		{
			name: "pv conditions with a disallowed type first, protocols, error and readiness",
			pv: cosiv1alpha2.BucketClaimStatus{
				ReadyToUse: ptr.To(true),
				Protocols:  s3,
				Conditions: []metav1.Condition{cond("Ready"), cond(cosiv1alpha2.ProvisionedConditionType)},
				Error:      &cosiv1alpha2.TimestampedError{Message: ptr.To("m")},
			},
		},
		{
			name:  "pv without protocols falls back to guest protocols",
			guest: cosiv1alpha2.BucketClaimStatus{ReadyToUse: ptr.To(true), Protocols: s3},
			pv:    cosiv1alpha2.BucketClaimStatus{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			guestBefore, pvBefore := tt.guest.DeepCopy(), tt.pv.DeepCopy()

			got, _ := guestClaimStatus(tt.guest, tt.pv)
			if len(got.Conditions) > 0 {
				got.Conditions[0].Reason = "changed"
			}
			got.Protocols[0] = cosiv1alpha2.ObjectProtocolGcs
			if got.Error != nil {
				*got.Error.Message = "changed"
			}
			*got.ReadyToUse = !*got.ReadyToUse

			if !reflect.DeepEqual(tt.pv, *pvBefore) {
				t.Errorf("pv status changed: %+v, want %+v", tt.pv, *pvBefore)
			}
			if !reflect.DeepEqual(tt.guest, *guestBefore) {
				t.Errorf("guest status changed: %+v, want %+v", tt.guest, *guestBefore)
			}
		})
	}
}
