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
	"context"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	cosiv1alpha2 "sigs.k8s.io/container-object-storage-interface/client/apis/objectstorage/v1alpha2"
	cosi "sigs.k8s.io/container-object-storage-interface/proto"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	testAccessUID            = "44444444-4444-4444-4444-444444444444"
	testAccountID            = accountPrefix + testAccessUID
	testSupervisorAccessName = testClusterUID + "-" + testAccessUID
)

func guestAccess() *cosiv1alpha2.BucketAccess {
	return &cosiv1alpha2.BucketAccess{
		ObjectMeta: metav1.ObjectMeta{Name: "access", Namespace: "app", UID: testAccessUID},
		Spec: cosiv1alpha2.BucketAccessSpec{
			BucketAccessClassName: "access-class",
			Protocol:              cosiv1alpha2.ObjectProtocolS3,
		},
	}
}

// grantedAccessSpec is the Supervisor access spec that granting grantRequest
// for guestAccess creates.
func grantedAccessSpec() cosiv1alpha2.BucketAccessSpec {
	return cosiv1alpha2.BucketAccessSpec{
		BucketClaims: []cosiv1alpha2.BucketClaimAccess{{
			BucketClaimName: testSupervisorClaimName,
			AccessModes: cosiv1alpha2.BucketAccessModes{
				ObjectData:     cosiv1alpha2.BucketAccessModeReadOnly,
				ObjectMetadata: cosiv1alpha2.BucketAccessModeReadWrite,
			},
			AccessSecretName: testSupervisorAccessName,
		}},
		BucketAccessClassName: "access-class",
		Protocol:              cosiv1alpha2.ObjectProtocolS3,
	}
}

func supervisorAccess(ready bool) *cosiv1alpha2.BucketAccess {
	return &cosiv1alpha2.BucketAccess{
		ObjectMeta: metav1.ObjectMeta{Name: testSupervisorAccessName, Namespace: testHostingNS},
		Spec:       grantedAccessSpec(),
		Status:     cosiv1alpha2.BucketAccessStatus{ReadyToUse: ptr.To(ready)},
	}
}

// provisionedSupervisorAccess is ready the way a Supervisor that reports conditions says so.
func provisionedSupervisorAccess() *cosiv1alpha2.BucketAccess {
	access := supervisorAccess(false)
	access.Status.ReadyToUse = nil
	access.Status.Conditions = []metav1.Condition{{
		Type: cosiv1alpha2.ProvisionedConditionType, Status: metav1.ConditionTrue,
	}}
	return access
}

func accessSecret(data map[string]string) *corev1.Secret {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: testSupervisorAccessName, Namespace: testHostingNS}}
	secret.Data = map[string][]byte{}
	for k, v := range data {
		secret.Data[k] = []byte(v)
	}
	return secret
}

var s3Credentials = map[string]string{
	string(cosiv1alpha2.CredentialVar_S3_AccessKeyId):     "key-id",
	string(cosiv1alpha2.CredentialVar_S3_AccessSecretKey): "secret-key",
}

func grantRequest() *cosi.DriverGrantBucketAccessRequest {
	return &cosi.DriverGrantBucketAccessRequest{
		AccountId:          testAccountID,
		Protocol:           &cosi.ObjectProtocol{Type: cosi.ObjectProtocol_S3},
		AuthenticationType: &cosi.AuthenticationType{Type: cosi.AuthenticationType_KEY},
		Buckets: []*cosi.DriverGrantBucketAccessRequest_AccessRequestedBucket{{
			BucketId:                 testBucketID,
			ObjectDataAccessMode:     &cosi.AccessMode{Mode: cosi.AccessMode_READ_ONLY},
			ObjectMetadataAccessMode: &cosi.AccessMode{Mode: cosi.AccessMode_READ_WRITE},
		}},
	}
}

func TestDriverGenerateBucketAccessId(t *testing.T) {
	s3 := &cosi.ObjectProtocol{Type: cosi.ObjectProtocol_S3}
	key := &cosi.AuthenticationType{Type: cosi.AuthenticationType_KEY}
	tests := []struct {
		name    string
		account string
		proto   *cosi.ObjectProtocol
		auth    *cosi.AuthenticationType
		want    codes.Code
	}{
		{"access account", testAccountID, s3, key, codes.OK},
		{"no prefix", testAccessUID, s3, key, codes.InvalidArgument},
		{"not a UID", accountPrefix + "x", s3, key, codes.InvalidArgument},
		{"service account auth", testAccountID, s3, &cosi.AuthenticationType{Type: cosi.AuthenticationType_SERVICE_ACCOUNT}, codes.InvalidArgument},
		{"azure", testAccountID, &cosi.ObjectProtocol{Type: cosi.ObjectProtocol_AZURE}, key, codes.InvalidArgument},
	}
	f := newFixture(t, nil, nil)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := f.p.DriverGenerateBucketAccessId(context.Background(), &cosi.DriverGenerateBucketAccessIdRequest{
				AccountName: tc.account, Protocol: tc.proto, AuthenticationType: tc.auth,
			})
			wantCode(t, err, tc.want)
			if tc.want == codes.OK && resp.GetAccountId() != tc.account {
				t.Fatalf("account ID = %q, want %q", resp.GetAccountId(), tc.account)
			}
		})
	}
}

func TestDriverGrantBucketAccess(t *testing.T) {
	ready := []client.Object{supervisorAccess(true), accessSecret(s3Credentials), readySupervisorClaim(), supervisorBucket(s3Info)}
	tests := []struct {
		name       string
		guest      []client.Object
		supervisor []client.Object
		mutate     func(*cosi.DriverGrantBucketAccessRequest)
		want       codes.Code
	}{
		{
			name:       "returns the credentials once the Supervisor access is ready",
			guest:      []client.Object{guestAccess()},
			supervisor: ready,
			want:       codes.OK,
		},
		{
			name:       "returns the credentials when the Supervisor access reports only the Provisioned condition",
			guest:      []client.Object{guestAccess()},
			supervisor: []client.Object{provisionedSupervisorAccess(), accessSecret(s3Credentials), readySupervisorClaim(), supervisorBucket(s3Info)},
			want:       codes.OK,
		},
		{
			name:       "creates the access and retries until ready",
			guest:      []client.Object{guestAccess()},
			supervisor: []client.Object{readySupervisorClaim(), supervisorBucket(s3Info)},
			want:       codes.Unavailable,
		},
		{
			name:       "waits while the Supervisor access is not ready",
			guest:      []client.Object{guestAccess()},
			supervisor: []client.Object{supervisorAccess(false), accessSecret(s3Credentials), readySupervisorClaim(), supervisorBucket(s3Info)},
			want:       codes.Unavailable,
		},
		{
			name:  "waits while the Supervisor access reports an error",
			guest: []client.Object{guestAccess()},
			supervisor: []client.Object{func() client.Object {
				a := supervisorAccess(true)
				a.Status.Error = &cosiv1alpha2.TimestampedError{Message: ptr.To("failed")}
				return a
			}(), accessSecret(s3Credentials), readySupervisorClaim(), supervisorBucket(s3Info)},
			want: codes.Unavailable,
		},
		{
			name:       "waits while the access secret is missing",
			guest:      []client.Object{guestAccess()},
			supervisor: []client.Object{supervisorAccess(true), readySupervisorClaim(), supervisorBucket(s3Info)},
			want:       codes.Unavailable,
		},
		{
			name:       "waits while the access secret has no credentials",
			guest:      []client.Object{guestAccess()},
			supervisor: []client.Object{supervisorAccess(true), accessSecret(nil), readySupervisorClaim(), supervisorBucket(s3Info)},
			want:       codes.Unavailable,
		},
		{
			name:       "the Supervisor claim for the bucket is missing",
			guest:      []client.Object{guestAccess()},
			supervisor: []client.Object{supervisorAccess(true), accessSecret(s3Credentials)},
			want:       codes.NotFound,
		},
		{
			name:       "guest access is missing",
			supervisor: ready,
			want:       codes.NotFound,
		},
		{
			name:  "service account authentication",
			guest: []client.Object{guestAccess()},
			mutate: func(r *cosi.DriverGrantBucketAccessRequest) {
				r.AuthenticationType = &cosi.AuthenticationType{Type: cosi.AuthenticationType_SERVICE_ACCOUNT}
			},
			want: codes.InvalidArgument,
		},
		{
			name:  "more than one bucket",
			guest: []client.Object{guestAccess()},
			mutate: func(r *cosi.DriverGrantBucketAccessRequest) {
				r.Buckets = append(r.Buckets, r.Buckets[0])
			},
			want: codes.OutOfRange,
		},
		{
			name:   "bad account",
			guest:  []client.Object{guestAccess()},
			mutate: func(r *cosi.DriverGrantBucketAccessRequest) { r.AccountId = "other" },
			want:   codes.InvalidArgument,
		},
		{
			name:   "bad bucket ID",
			guest:  []client.Object{guestAccess()},
			mutate: func(r *cosi.DriverGrantBucketAccessRequest) { r.Buckets[0].BucketId = "other" },
			want:   codes.InvalidArgument,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, tc.guest, tc.supervisor)
			req := grantRequest()
			if tc.mutate != nil {
				tc.mutate(req)
			}
			resp, err := f.p.DriverGrantBucketAccess(context.Background(), req)
			wantCode(t, err, tc.want)
			if tc.want != codes.OK {
				return
			}
			if got := resp.GetCredentials().GetS3(); got.GetAccessKeyId() != "key-id" || got.GetAccessSecretKey() != "secret-key" {
				t.Fatalf("credentials = %v", got)
			}
			if len(resp.GetBuckets()) != 1 || resp.GetBuckets()[0].GetBucketId() != testBucketID ||
				resp.GetBuckets()[0].GetBucketInfo().GetS3().GetBucketName() != "real-bucket" ||
				resp.GetBuckets()[0].GetBucketInfo().GetS3().GetAddressingStyle().GetStyle() != cosi.S3AddressingStyle_PATH {
				t.Fatalf("buckets = %v", resp.GetBuckets())
			}
		})
	}
}

func TestDriverGrantBucketAccessCreatesTheSupervisorCopy(t *testing.T) {
	f := newFixture(t, []client.Object{guestAccess()}, []client.Object{readySupervisorClaim(), supervisorBucket(s3Info)})
	_, err := f.p.DriverGrantBucketAccess(context.Background(), grantRequest())
	wantCode(t, err, codes.Unavailable)

	got := &cosiv1alpha2.BucketAccess{}
	key := client.ObjectKey{Namespace: testHostingNS, Name: testSupervisorAccessName}
	if err := f.supervisor.Get(context.Background(), key, got); err != nil {
		t.Fatalf("Supervisor access: %v", err)
	}
	if got.Spec.BucketAccessClassName != "access-class" || got.Spec.Protocol != cosiv1alpha2.ObjectProtocolS3 {
		t.Fatalf("spec = %+v", got.Spec)
	}
	want := cosiv1alpha2.BucketClaimAccess{
		BucketClaimName:  testSupervisorClaimName,
		AccessSecretName: testSupervisorAccessName,
		AccessModes: cosiv1alpha2.BucketAccessModes{
			ObjectData:     cosiv1alpha2.BucketAccessModeReadOnly,
			ObjectMetadata: cosiv1alpha2.BucketAccessModeReadWrite,
		},
	}
	if len(got.Spec.BucketClaims) != 1 || got.Spec.BucketClaims[0] != want {
		t.Fatalf("bucket claims = %+v, want %+v", got.Spec.BucketClaims, want)
	}
	if got.Labels[labelClusterUID] != testClusterUID {
		t.Fatalf("labels = %v", got.Labels)
	}

	// A retry finds the copy that already exists.
	_, err = f.p.DriverGrantBucketAccess(context.Background(), grantRequest())
	wantCode(t, err, codes.Unavailable)
}

func TestDriverRevokeBucketAccess(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, nil, []client.Object{supervisorAccess(true)})
	req := &cosi.DriverRevokeBucketAccessRequest{AccountId: testAccountID}

	if _, err := f.p.DriverRevokeBucketAccess(ctx, req); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	err := f.supervisor.Get(ctx, client.ObjectKey{Namespace: testHostingNS, Name: testSupervisorAccessName}, &cosiv1alpha2.BucketAccess{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("access should be gone, got err=%v", err)
	}
	if _, err := f.p.DriverRevokeBucketAccess(ctx, req); err != nil {
		t.Fatalf("revoking an access that is already gone must succeed: %v", err)
	}
	_, err = f.p.DriverRevokeBucketAccess(ctx, &cosi.DriverRevokeBucketAccessRequest{AccountId: "other"})
	wantCode(t, err, codes.InvalidArgument)
}

func TestDriverGrantBucketAccessRejectsAnAccessMadeForAnotherGrant(t *testing.T) {
	tests := []struct {
		name   string
		change func(*cosiv1alpha2.BucketAccessSpec)
	}{
		{"another claim", func(s *cosiv1alpha2.BucketAccessSpec) { s.BucketClaims[0].BucketClaimName = "other-claim" }},
		{"other modes", func(s *cosiv1alpha2.BucketAccessSpec) {
			s.BucketClaims[0].AccessModes.ObjectData = cosiv1alpha2.BucketAccessModeReadWrite
		}},
		{"another class", func(s *cosiv1alpha2.BucketAccessSpec) { s.BucketAccessClassName = "other-class" }},
		{"another protocol", func(s *cosiv1alpha2.BucketAccessSpec) { s.Protocol = cosiv1alpha2.ObjectProtocolAzure }},
		{"two claims", func(s *cosiv1alpha2.BucketAccessSpec) {
			s.BucketClaims = append(s.BucketClaims, s.BucketClaims[0])
		}},
		{"no claims", func(s *cosiv1alpha2.BucketAccessSpec) { s.BucketClaims = nil }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			existing := supervisorAccess(true)
			tc.change(&existing.Spec)
			f := newFixture(t, []client.Object{guestAccess()},
				[]client.Object{existing, accessSecret(s3Credentials), readySupervisorClaim(), supervisorBucket(s3Info)})

			resp, err := f.p.DriverGrantBucketAccess(context.Background(), grantRequest())
			wantCode(t, err, codes.AlreadyExists)
			if resp != nil {
				t.Fatalf("the credentials of another grant were returned: %v", resp)
			}
		})
	}
}

func TestDriverGrantBucketAccessShowsTheSupervisorError(t *testing.T) {
	failed := supervisorAccess(true)
	failed.Status.Error = &cosiv1alpha2.TimestampedError{Message: ptr.To("no access policy for the object store")}
	f := newFixture(t, []client.Object{guestAccess()},
		[]client.Object{failed, accessSecret(s3Credentials), readySupervisorClaim(), supervisorBucket(s3Info)})

	_, err := f.p.DriverGrantBucketAccess(context.Background(), grantRequest())
	wantCode(t, err, codes.Unavailable)
	if got := status.Convert(err).Message(); !strings.Contains(got, "no access policy for the object store") {
		t.Fatalf("message %q does not carry the Supervisor error", got)
	}
}

func TestDriverRevokeBucketAccessWaitsForTheAccessToBeGone(t *testing.T) {
	ctx := context.Background()
	held := supervisorAccess(true)
	held.Finalizers = []string{"test/hold"}
	f := newFixture(t, nil, []client.Object{held})
	req := &cosi.DriverRevokeBucketAccessRequest{AccountId: testAccountID}
	key := client.ObjectKey{Namespace: testHostingNS, Name: testSupervisorAccessName}

	_, err := f.p.DriverRevokeBucketAccess(ctx, req)
	wantCode(t, err, codes.Unavailable)
	got := &cosiv1alpha2.BucketAccess{}
	if err := f.supervisor.Get(ctx, key, got); err != nil || got.DeletionTimestamp.IsZero() {
		t.Fatalf("the access should be deleting, got err=%v deletionTimestamp=%v", err, got.DeletionTimestamp)
	}

	got.Finalizers = nil
	if err := f.supervisor.Update(ctx, got); err != nil {
		t.Fatalf("release the access: %v", err)
	}
	if _, err := f.p.DriverRevokeBucketAccess(ctx, req); err != nil {
		t.Fatalf("revoke once the access is gone: %v", err)
	}
}

func TestApiAccessMode(t *testing.T) {
	tests := []struct {
		in   cosi.AccessMode_Mode
		want cosiv1alpha2.BucketAccessMode
	}{
		{cosi.AccessMode_READ_WRITE, cosiv1alpha2.BucketAccessModeReadWrite},
		{cosi.AccessMode_READ_ONLY, cosiv1alpha2.BucketAccessModeReadOnly},
		{cosi.AccessMode_WRITE_ONLY, cosiv1alpha2.BucketAccessModeWriteOnly},
		{cosi.AccessMode_ANY, ""},
		{cosi.AccessMode_UNKNOWN, ""},
	}
	for _, tc := range tests {
		if got := apiAccessMode(&cosi.AccessMode{Mode: tc.in}); got != tc.want {
			t.Errorf("apiAccessMode(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if got := apiAccessMode(nil); got != "" {
		t.Errorf("apiAccessMode(nil) = %q, want empty", got)
	}
}

func TestFindBucketAccessIgnoresOtherAccesses(t *testing.T) {
	other := guestAccess()
	other.Name, other.UID = "other", types.UID("55555555-5555-5555-5555-555555555555")
	f := newFixture(t, []client.Object{other}, nil)
	_, err := f.p.DriverGrantBucketAccess(context.Background(), grantRequest())
	wantCode(t, err, codes.NotFound)
}

func TestDriverRevokeBucketAccessShowsTheSupervisorError(t *testing.T) {
	ctx := context.Background()
	stuck := supervisorAccess(true)
	stuck.Finalizers = []string{"test/hold"}
	stuck.Status.Error = &cosiv1alpha2.TimestampedError{Message: ptr.To("the object store refused the deletion")}
	f := newFixture(t, nil, []client.Object{stuck})
	req := &cosi.DriverRevokeBucketAccessRequest{AccountId: testAccountID}
	key := client.ObjectKey{Namespace: testHostingNS, Name: testSupervisorAccessName}

	_, err := f.p.DriverRevokeBucketAccess(ctx, req)
	wantCode(t, err, codes.Unavailable)
	if got := status.Convert(err).Message(); !strings.Contains(got, "the object store refused the deletion") {
		t.Fatalf("message %q does not carry the Supervisor error", got)
	}

	got := &cosiv1alpha2.BucketAccess{}
	if err := f.supervisor.Get(ctx, key, got); err != nil {
		t.Fatalf("get the access: %v", err)
	}
	got.Status.Error = nil
	if err := f.supervisor.Update(ctx, got); err != nil {
		t.Fatalf("clear the access error: %v", err)
	}
	_, err = f.p.DriverRevokeBucketAccess(ctx, req)
	wantCode(t, err, codes.Unavailable)
	if msg := status.Convert(err).Message(); strings.Contains(msg, "reports an error") {
		t.Fatalf("message %q still reports an error after recovery", msg)
	}

	if err := f.supervisor.Get(ctx, key, got); err != nil {
		t.Fatalf("get the access: %v", err)
	}
	got.Finalizers = nil
	if err := f.supervisor.Update(ctx, got); err != nil {
		t.Fatalf("release the access: %v", err)
	}
	if _, err := f.p.DriverRevokeBucketAccess(ctx, req); err != nil {
		t.Fatalf("revoke once the access is gone: %v", err)
	}
}
