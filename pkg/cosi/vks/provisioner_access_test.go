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
	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
)

const (
	testAccessUID            = "44444444-4444-4444-4444-444444444444"
	testAccountID            = accountPrefix + testAccessUID
	testSupervisorAccessName = testClusterUID + "-" + testAccessUID
	testSupervisorSecretName = testClusterUID + "-app.keys"
)

// guestObjects is the guest access and the guest Bucket that it lists.
func guestObjects() []client.Object {
	return []client.Object{guestAccess(), guestBucket(testGuestUID)}
}

func guestAccess() *cosiv1alpha2.BucketAccess {
	return &cosiv1alpha2.BucketAccess{
		ObjectMeta: metav1.ObjectMeta{Name: "access", Namespace: "app", UID: testAccessUID},
		Spec: cosiv1alpha2.BucketAccessSpec{
			BucketClaims:          []cosiv1alpha2.BucketClaimAccess{{BucketClaimName: "claim", AccessSecretName: "keys"}},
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
			AccessSecretName: testSupervisorSecretName,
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
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: testSupervisorSecretName, Namespace: testHostingNS}}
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
			guest:      guestObjects(),
			supervisor: ready,
			want:       codes.OK,
		},
		{
			name:       "returns the credentials when the Supervisor access reports only the Provisioned condition",
			guest:      guestObjects(),
			supervisor: []client.Object{provisionedSupervisorAccess(), accessSecret(s3Credentials), readySupervisorClaim(), supervisorBucket(s3Info)},
			want:       codes.OK,
		},
		{
			name:       "creates the access and retries until ready",
			guest:      guestObjects(),
			supervisor: []client.Object{readySupervisorClaim(), supervisorBucket(s3Info)},
			want:       codes.Unavailable,
		},
		{
			name:       "waits while the Supervisor access is not ready",
			guest:      guestObjects(),
			supervisor: []client.Object{supervisorAccess(false), accessSecret(s3Credentials), readySupervisorClaim(), supervisorBucket(s3Info)},
			want:       codes.Unavailable,
		},
		{
			name:  "waits while the Supervisor access reports an error",
			guest: guestObjects(),
			supervisor: []client.Object{func() client.Object {
				a := supervisorAccess(true)
				a.Status.Error = &cosiv1alpha2.TimestampedError{Message: ptr.To("failed")}
				return a
			}(), accessSecret(s3Credentials), readySupervisorClaim(), supervisorBucket(s3Info)},
			want: codes.Unavailable,
		},
		{
			name:       "waits while the access secret is missing",
			guest:      guestObjects(),
			supervisor: []client.Object{supervisorAccess(true), readySupervisorClaim(), supervisorBucket(s3Info)},
			want:       codes.Unavailable,
		},
		{
			name:       "waits while the access secret has no credentials",
			guest:      guestObjects(),
			supervisor: []client.Object{supervisorAccess(true), accessSecret(nil), readySupervisorClaim(), supervisorBucket(s3Info)},
			want:       codes.Unavailable,
		},
		{
			name:       "the Supervisor claim for the bucket is missing",
			guest:      guestObjects(),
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
			guest: guestObjects(),
			mutate: func(r *cosi.DriverGrantBucketAccessRequest) {
				r.AuthenticationType = &cosi.AuthenticationType{Type: cosi.AuthenticationType_SERVICE_ACCOUNT}
			},
			want: codes.InvalidArgument,
		},
		{
			name:  "the same bucket twice",
			guest: guestObjects(),
			mutate: func(r *cosi.DriverGrantBucketAccessRequest) {
				r.Buckets = append(r.Buckets, r.Buckets[0])
			},
			want: codes.InvalidArgument,
		},
		{
			name:   "bad account",
			guest:  guestObjects(),
			mutate: func(r *cosi.DriverGrantBucketAccessRequest) { r.AccountId = "other" },
			want:   codes.InvalidArgument,
		},
		{
			name:   "bad bucket ID",
			guest:  guestObjects(),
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
	f := newFixture(t, guestObjects(), []client.Object{readySupervisorClaim(), supervisorBucket(s3Info)})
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
		AccessSecretName: testSupervisorSecretName,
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
		{"another secret name", func(s *cosiv1alpha2.BucketAccessSpec) { s.BucketClaims[0].AccessSecretName = "other-secret" }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			existing := supervisorAccess(true)
			tc.change(&existing.Spec)
			f := newFixture(t, guestObjects(),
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
	f := newFixture(t, guestObjects(),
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

const (
	testSecondGuestUID        = "7cb84202-5d85-4d33-9633-998f6e27eb8d"
	testSecondBucketID        = guestBucketPrefix + testSecondGuestUID
	testSecondSupervisorClaim = testClusterUID + "-" + testSecondGuestUID
	testSecondSupBucket       = "supervisor-bucket-2"
	testSecondSecretName      = testClusterUID + "-app.keys2"
)

// twoBucketGuest is the guest access that lists two claims, and the guest Buckets of both.
func twoBucketGuest() []client.Object {
	access := guestAccess()
	access.Spec.BucketClaims = append(access.Spec.BucketClaims,
		cosiv1alpha2.BucketClaimAccess{BucketClaimName: "claim2", AccessSecretName: "keys2"})
	second := guestBucket(testSecondGuestUID)
	second.Name = testSecondBucketID
	second.Spec.BucketClaimRef.Name = "claim2"
	return []client.Object{access, guestBucket(testGuestUID), second}
}

// twoBucketSupervisor is the Supervisor side of twoBucketGuest: both claims, both buckets, and the
// Secret of each entry.
func twoBucketSupervisor() []client.Object {
	claim := readySupervisorClaim()
	claim.Name = testSecondSupervisorClaim
	claim.Status.BoundBucketName = testSecondSupBucket
	bucket := supervisorBucket(map[string]string{
		string(cosiv1alpha2.BucketInfoVar_S3_BucketName):      "real-bucket-2",
		string(cosiv1alpha2.BucketInfoVar_S3_AddressingStyle): "virtual",
	})
	bucket.Name = testSecondSupBucket
	secret := accessSecret(s3Credentials)
	secret.Name = testSecondSecretName
	return []client.Object{readySupervisorClaim(), supervisorBucket(s3Info), claim, bucket, accessSecret(s3Credentials), secret}
}

func twoBucketRequest() *cosi.DriverGrantBucketAccessRequest {
	req := grantRequest()
	req.Buckets = append(req.Buckets, &cosi.DriverGrantBucketAccessRequest_AccessRequestedBucket{
		BucketId:             testSecondBucketID,
		ObjectDataAccessMode: &cosi.AccessMode{Mode: cosi.AccessMode_WRITE_ONLY},
	})
	return req
}

func twoBucketSupervisorAccess() *cosiv1alpha2.BucketAccess {
	access := supervisorAccess(true)
	access.Spec.BucketClaims = append(access.Spec.BucketClaims, cosiv1alpha2.BucketClaimAccess{
		BucketClaimName:  testSecondSupervisorClaim,
		AccessModes:      cosiv1alpha2.BucketAccessModes{ObjectData: cosiv1alpha2.BucketAccessModeWriteOnly},
		AccessSecretName: testSecondSecretName,
	})
	return access
}

func TestDriverGrantBucketAccessSeveralBuckets(t *testing.T) {
	f := newFixture(t, twoBucketGuest(), append(twoBucketSupervisor(), twoBucketSupervisorAccess()))

	resp, err := f.p.DriverGrantBucketAccess(context.Background(), twoBucketRequest())
	if err != nil {
		t.Fatalf("grant: %v", err)
	}
	if got := resp.GetCredentials().GetS3(); got.GetAccessKeyId() != "key-id" || got.GetAccessSecretKey() != "secret-key" {
		t.Fatalf("credentials = %v", got)
	}
	got := resp.GetBuckets()
	if len(got) != 2 {
		t.Fatalf("buckets = %v, want two", got)
	}
	want := []struct {
		id, name string
		style    cosi.S3AddressingStyle_Style
	}{
		{testBucketID, "real-bucket", cosi.S3AddressingStyle_PATH},
		{testSecondBucketID, "real-bucket-2", cosi.S3AddressingStyle_VIRTUAL},
	}
	for i, w := range want {
		s3 := got[i].GetBucketInfo().GetS3()
		if got[i].GetBucketId() != w.id || s3.GetBucketName() != w.name || s3.GetAddressingStyle().GetStyle() != w.style {
			t.Fatalf("bucket %d = %v, want %+v", i, got[i], w)
		}
	}
}

func TestDriverGrantBucketAccessCreatesAnEntryPerBucket(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, twoBucketGuest(), twoBucketSupervisor()[:4])

	_, err := f.p.DriverGrantBucketAccess(ctx, twoBucketRequest())
	wantCode(t, err, codes.Unavailable)

	got := &cosiv1alpha2.BucketAccess{}
	if err := f.supervisor.Get(ctx, client.ObjectKey{Namespace: testHostingNS, Name: testSupervisorAccessName}, got); err != nil {
		t.Fatalf("Supervisor access: %v", err)
	}
	want := twoBucketSupervisorAccess().Spec.BucketClaims
	if len(got.Spec.BucketClaims) != len(want) {
		t.Fatalf("bucket claims = %+v, want %+v", got.Spec.BucketClaims, want)
	}
	for i := range want {
		if got.Spec.BucketClaims[i] != want[i] {
			t.Fatalf("entry %d = %+v, want %+v", i, got.Spec.BucketClaims[i], want[i])
		}
	}

	// A retry that lists the buckets in another order finds the copy that already exists.
	req := twoBucketRequest()
	req.Buckets[0], req.Buckets[1] = req.Buckets[1], req.Buckets[0]
	_, err = f.p.DriverGrantBucketAccess(ctx, req)
	wantCode(t, err, codes.Unavailable)
}

func TestDriverGrantBucketAccessRejectsABadBucketList(t *testing.T) {
	tooMany := func(r *cosi.DriverGrantBucketAccessRequest) {
		for len(r.Buckets) <= cositypes.MaxBucketsPerAccess {
			r.Buckets = append(r.Buckets, r.Buckets[0])
		}
	}
	tests := []struct {
		name   string
		guest  func() []client.Object
		mutate func(*cosi.DriverGrantBucketAccessRequest)
		want   codes.Code
	}{
		{"no buckets", twoBucketGuest, func(r *cosi.DriverGrantBucketAccessRequest) { r.Buckets = nil }, codes.InvalidArgument},
		{"more buckets than an access may have", twoBucketGuest, tooMany, codes.InvalidArgument},
		{"the access does not list the claim of the bucket", func() []client.Object {
			objs := twoBucketGuest()
			access := objs[0].(*cosiv1alpha2.BucketAccess)
			access.Spec.BucketClaims = access.Spec.BucketClaims[:1]
			return objs
		}, nil, codes.FailedPrecondition},
		{"the bucket belongs to another claim", func() []client.Object {
			objs := twoBucketGuest()
			objs[2].(*cosiv1alpha2.Bucket).Spec.BucketClaimRef.UID = testGuestUID
			return objs
		}, nil, codes.FailedPrecondition},
		{"the claim is in another namespace", func() []client.Object {
			objs := twoBucketGuest()
			objs[2].(*cosiv1alpha2.Bucket).Spec.BucketClaimRef.Namespace = "other"
			return objs
		}, nil, codes.FailedPrecondition},
		{"the secret name is too long once prefixed", func() []client.Object {
			objs := twoBucketGuest()
			objs[0].(*cosiv1alpha2.BucketAccess).Spec.BucketClaims[1].AccessSecretName = strings.Repeat("a", 240)
			return objs
		}, nil, codes.InvalidArgument},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, tc.guest(), twoBucketSupervisor())
			req := twoBucketRequest()
			if tc.mutate != nil {
				tc.mutate(req)
			}
			_, err := f.p.DriverGrantBucketAccess(context.Background(), req)
			wantCode(t, err, tc.want)
			list := &cosiv1alpha2.BucketAccessList{}
			if err := f.supervisor.List(context.Background(), list); err != nil || len(list.Items) != 0 {
				t.Fatalf("no Supervisor access should be created, got %d (err=%v)", len(list.Items), err)
			}
		})
	}
}
