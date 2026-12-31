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
	"errors"
	"strings"
	"testing"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	cosiv1alpha2 "sigs.k8s.io/container-object-storage-interface/client/apis/objectstorage/v1alpha2"
	cosi "sigs.k8s.io/container-object-storage-interface/proto"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/vks/config"
)

const (
	testHostingNS           = "cluster-ns"
	testBucketID            = guestBucketPrefix + testGuestUID
	testSupervisorClaimName = testClusterUID + "-" + testGuestUID
	testSupBucket           = "supervisor-bucket"
)

// fixture is a Provisioner over fake guest and Supervisor clusters.
type fixture struct {
	p          *Provisioner
	supervisor client.Client
}

func guestBucket(claimUID types.UID) *cosiv1alpha2.Bucket {
	return &cosiv1alpha2.Bucket{
		ObjectMeta: metav1.ObjectMeta{Name: testBucketID},
		Spec: cosiv1alpha2.BucketSpec{
			BucketClaimRef: cosiv1alpha2.BucketClaimReference{Name: "claim", Namespace: "app", UID: claimUID},
		},
	}
}

func claimWithUID(uid types.UID) *cosiv1alpha2.BucketClaim {
	return &cosiv1alpha2.BucketClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "app", UID: uid},
		Spec: cosiv1alpha2.BucketClaimSpec{
			BucketClassName: "class",
			Protocols:       []cosiv1alpha2.ObjectProtocol{cosiv1alpha2.ObjectProtocolS3},
		},
	}
}

func readySupervisorClaim() *cosiv1alpha2.BucketClaim {
	return &cosiv1alpha2.BucketClaim{
		ObjectMeta: metav1.ObjectMeta{Name: testSupervisorClaimName, Namespace: testHostingNS},
		Spec: cosiv1alpha2.BucketClaimSpec{
			BucketClassName: "class",
			Protocols:       []cosiv1alpha2.ObjectProtocol{cosiv1alpha2.ObjectProtocolS3},
		},
		Status: cosiv1alpha2.BucketClaimStatus{
			ReadyToUse:      ptr.To(true),
			BoundBucketName: testSupBucket,
		},
	}
}

// provisionedSupervisorClaim is ready the way a Supervisor that reports conditions says so.
func provisionedSupervisorClaim() *cosiv1alpha2.BucketClaim {
	claim := readySupervisorClaim()
	claim.Status.ReadyToUse = nil
	claim.Status.Conditions = []metav1.Condition{{
		Type: cosiv1alpha2.ProvisionedConditionType, Status: metav1.ConditionTrue,
	}}
	return claim
}

func supervisorBucket(info map[string]string) *cosiv1alpha2.Bucket {
	return &cosiv1alpha2.Bucket{
		ObjectMeta: metav1.ObjectMeta{Name: testSupBucket},
		Status:     cosiv1alpha2.BucketStatus{BucketInfo: info},
	}
}

var s3Info = map[string]string{
	string(cosiv1alpha2.BucketInfoVar_S3_BucketName):      "real-bucket",
	string(cosiv1alpha2.BucketInfoVar_S3_Endpoint):        "https://s3.example.test",
	string(cosiv1alpha2.BucketInfoVar_S3_Region):          "region-1",
	string(cosiv1alpha2.BucketInfoVar_S3_AddressingStyle): "path",
}

func newFixture(t *testing.T, guest, supervisor []client.Object) *fixture {
	t.Helper()
	build := func(objs []client.Object) client.Client {
		return fake.NewClientBuilder().WithScheme(Scheme()).WithObjects(objs...).Build()
	}
	sup := build(supervisor)
	p, err := NewProvisioner(
		NewGuestClient(build(guest)),
		ctrlSupervisor{c: sup, namespace: testHostingNS},
		config.ClusterIdentity{Namespace: testHostingNS, UID: testClusterUID},
		zap.NewNop().Sugar(),
	)
	if err != nil {
		t.Fatalf("NewProvisioner: %v", err)
	}
	return &fixture{p: p, supervisor: sup}
}

func wantCode(t *testing.T, err error, want codes.Code) {
	t.Helper()
	if got := status.Code(err); got != want {
		t.Fatalf("code = %v, want %v (error: %v)", got, want, err)
	}
}

func TestNewProvisionerRejectsBadIdentity(t *testing.T) {
	_, err := NewProvisioner(nil, nil, config.ClusterIdentity{Namespace: "ns", UID: "not-a-uid"}, zap.NewNop().Sugar())
	if err == nil {
		t.Fatal("expected an error for a cluster UID that is not canonical")
	}
}

func TestDriverGenerateBucketId(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want codes.Code
	}{
		{"claim bucket name", testBucketID, codes.OK},
		{"empty", "", codes.InvalidArgument},
		{"no prefix", testGuestUID, codes.InvalidArgument},
		{"prefix without a UID", guestBucketPrefix + "x", codes.InvalidArgument},
		{"upper-case UID", guestBucketPrefix + "6BA73191-774C-4C22-8522-887E5D16DA7C", codes.InvalidArgument},
	}
	f := newFixture(t, nil, nil)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := f.p.DriverGenerateBucketId(context.Background(), &cosi.DriverGenerateBucketIdRequest{Name: tc.in})
			wantCode(t, err, tc.want)
			if tc.want == codes.OK && resp.GetBucketId() != tc.in {
				t.Fatalf("bucket ID = %q, want %q", resp.GetBucketId(), tc.in)
			}
		})
	}
}

func TestDriverCreateBucket(t *testing.T) {
	otherUID := types.UID("33333333-3333-3333-3333-333333333333")
	existingName := claimWithUID(testGuestUID)
	existingName.Spec.ExistingBucketName = "bc-" + string(otherUID)
	failed := readySupervisorClaim()
	failed.Status.Error = &cosiv1alpha2.TimestampedError{Message: ptr.To("failed")}
	notReady := readySupervisorClaim()
	notReady.Status.ReadyToUse = ptr.To(false)

	tests := []struct {
		name                   string
		guest                  []client.Object
		supervisor             []client.Object
		bucketID               string
		want                   codes.Code
		wantCreate             bool // a Supervisor claim must exist afterwards
		wantExistingBucketName string
	}{
		{
			name:       "creates the claim and retries until ready",
			guest:      []client.Object{guestBucket(testGuestUID), claimWithUID(testGuestUID)},
			bucketID:   testBucketID,
			want:       codes.Unavailable,
			wantCreate: true,
		},
		{
			name:       "returns the bucket once the Supervisor claim is ready",
			guest:      []client.Object{guestBucket(testGuestUID), claimWithUID(testGuestUID)},
			supervisor: []client.Object{readySupervisorClaim(), supervisorBucket(s3Info)},
			bucketID:   testBucketID,
			want:       codes.OK,
			wantCreate: true,
		},
		{
			name:       "waits while the Supervisor claim reports not ready",
			guest:      []client.Object{guestBucket(testGuestUID), claimWithUID(testGuestUID)},
			supervisor: []client.Object{notReady, supervisorBucket(s3Info)},
			bucketID:   testBucketID,
			want:       codes.Unavailable,
			wantCreate: true,
		},
		{
			name:       "waits while the Supervisor claim reports an error",
			guest:      []client.Object{guestBucket(testGuestUID), claimWithUID(testGuestUID)},
			supervisor: []client.Object{failed, supervisorBucket(s3Info)},
			bucketID:   testBucketID,
			want:       codes.Unavailable,
			wantCreate: true,
		},
		{
			name:       "waits while the Supervisor bucket has no S3 information",
			guest:      []client.Object{guestBucket(testGuestUID), claimWithUID(testGuestUID)},
			supervisor: []client.Object{readySupervisorClaim(), supervisorBucket(nil)},
			bucketID:   testBucketID,
			want:       codes.Unavailable,
			wantCreate: true,
		},
		{
			name:     "guest bucket is missing",
			guest:    []client.Object{claimWithUID(testGuestUID)},
			bucketID: testBucketID,
			want:     codes.NotFound,
		},
		{
			name:     "guest claim is missing",
			guest:    []client.Object{guestBucket(testGuestUID)},
			bucketID: testBucketID,
			want:     codes.NotFound,
		},
		{
			name:     "bucket belongs to another claim",
			guest:    []client.Object{guestBucket(otherUID), claimWithUID(testGuestUID)},
			bucketID: testBucketID,
			want:     codes.FailedPrecondition,
		},
		{
			name:     "claim was replaced",
			guest:    []client.Object{guestBucket(testGuestUID), claimWithUID(otherUID)},
			bucketID: testBucketID,
			want:     codes.FailedPrecondition,
		},
		{
			name:                   "forwards a COSI-owned static bucket to Supervisor",
			guest:                  []client.Object{guestBucket(testGuestUID), existingName},
			bucketID:               testBucketID,
			want:                   codes.Unavailable,
			wantCreate:             true,
			wantExistingBucketName: existingName.Spec.ExistingBucketName,
		},
		{
			name:     "bucket ID is not a claim bucket",
			bucketID: "other",
			want:     codes.InvalidArgument,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, tc.guest, tc.supervisor)
			resp, err := f.p.DriverCreateBucket(context.Background(), &cosi.DriverCreateBucketRequest{BucketId: tc.bucketID})
			wantCode(t, err, tc.want)

			if tc.want == codes.OK {
				s3 := resp.GetBucketInfo().GetS3()
				if s3.GetBucketName() != "real-bucket" || s3.GetEndpoint() != "https://s3.example.test" || s3.GetRegion() != "region-1" ||
					s3.GetAddressingStyle().GetStyle() != cosi.S3AddressingStyle_PATH {
					t.Fatalf("bucket info = %v", s3)
				}
			}
			got := &cosiv1alpha2.BucketClaim{}
			err = f.supervisor.Get(context.Background(), client.ObjectKey{Namespace: testHostingNS, Name: testSupervisorClaimName}, got)
			if !tc.wantCreate {
				if !apierrors.IsNotFound(err) {
					t.Fatalf("no Supervisor claim should exist, got err=%v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Supervisor claim: %v", err)
			}
			if tc.supervisor == nil {
				if got.Spec.BucketClassName != "class" || got.Labels[labelClusterUID] != testClusterUID {
					t.Fatalf("created claim = %+v", got)
				}
				if got.Spec.ExistingBucketName != tc.wantExistingBucketName {
					t.Fatalf("Supervisor existingBucketName = %q, want %q", got.Spec.ExistingBucketName, tc.wantExistingBucketName)
				}
			}
		})
	}
}

func TestDriverCreateBucketIsRepeatable(t *testing.T) {
	f := newFixture(t, []client.Object{guestBucket(testGuestUID), claimWithUID(testGuestUID)}, nil)
	for i := 0; i < 3; i++ {
		_, err := f.p.DriverCreateBucket(context.Background(), &cosi.DriverCreateBucketRequest{BucketId: testBucketID})
		wantCode(t, err, codes.Unavailable)
	}
}

func TestDriverCreateBucketReportsBuildAndSupervisorCreateErrors(t *testing.T) {
	t.Run("invalid Supervisor identity", func(t *testing.T) {
		f := newFixture(t, []client.Object{guestBucket(testGuestUID), claimWithUID(testGuestUID)}, nil)
		f.p.namer = supervisorNamer{cluster: config.ClusterIdentity{Namespace: testHostingNS, UID: "invalid"}}
		_, err := f.p.DriverCreateBucket(context.Background(), &cosi.DriverCreateBucketRequest{BucketId: testBucketID})
		wantCode(t, err, codes.Internal)
	})

	t.Run("Supervisor create API error", func(t *testing.T) {
		supervisor := fake.NewClientBuilder().WithScheme(Scheme()).WithInterceptorFuncs(interceptor.Funcs{
			Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
				return errors.New("API unavailable")
			},
		}).Build()
		f := newFixture(t, []client.Object{guestBucket(testGuestUID), claimWithUID(testGuestUID)}, nil)
		f.p.supervisor = ctrlSupervisor{c: supervisor, namespace: testHostingNS}
		_, err := f.p.DriverCreateBucket(context.Background(), &cosi.DriverCreateBucketRequest{BucketId: testBucketID})
		wantCode(t, err, codes.Unavailable)
	})
}

func TestCheckExistingClaimReportsSupervisorReadError(t *testing.T) {
	supervisor := fake.NewClientBuilder().WithScheme(Scheme()).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return errors.New("API unavailable")
		},
	}).Build()
	f := newFixture(t, nil, nil)
	f.p.supervisor = ctrlSupervisor{c: supervisor, namespace: testHostingNS}
	claim := readySupervisorClaim()
	wantCode(t, f.p.checkExistingClaim(context.Background(), claim), codes.Unavailable)
}

func TestDriverCreateStaticBucketClaimRetryKeepsTheSameSource(t *testing.T) {
	guest := claimWithUID(testGuestUID)
	guest.Spec.ExistingBucketName = "bc-33333333-3333-3333-3333-333333333333"
	f := newFixture(t, []client.Object{guestBucket(testGuestUID), guest}, nil)
	for i := 0; i < 2; i++ {
		_, err := f.p.DriverCreateBucket(context.Background(), &cosi.DriverCreateBucketRequest{BucketId: testBucketID})
		wantCode(t, err, codes.Unavailable)
	}
	created := &cosiv1alpha2.BucketClaim{}
	if err := f.supervisor.Get(context.Background(), client.ObjectKey{Namespace: testHostingNS, Name: testSupervisorClaimName}, created); err != nil {
		t.Fatal(err)
	}
	if created.Spec.ExistingBucketName != guest.Spec.ExistingBucketName {
		t.Fatalf("Supervisor static source = %q, want %q", created.Spec.ExistingBucketName, guest.Spec.ExistingBucketName)
	}
}

func TestDriverGetBucket(t *testing.T) {
	tests := []struct {
		name       string
		supervisor []client.Object
		bucketID   string
		want       codes.Code
	}{
		{"ready", []client.Object{readySupervisorClaim(), supervisorBucket(s3Info)}, testBucketID, codes.OK},
		{"ready by condition", []client.Object{provisionedSupervisorClaim(), supervisorBucket(s3Info)}, testBucketID, codes.OK},
		{"not ready", []client.Object{func() client.Object { c := readySupervisorClaim(); c.Status.ReadyToUse = ptr.To(false); return c }()}, testBucketID, codes.Unavailable},
		{"unknown", nil, testBucketID, codes.NotFound},
		{"bad ID", nil, "other", codes.InvalidArgument},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, nil, tc.supervisor)
			_, err := f.p.DriverGetBucket(context.Background(), &cosi.DriverGetBucketRequest{BucketId: tc.bucketID})
			wantCode(t, err, tc.want)
		})
	}
}

func TestDriverDeleteBucket(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, nil, []client.Object{readySupervisorClaim()})
	req := &cosi.DriverDeleteBucketRequest{BucketId: testBucketID}

	if _, err := f.p.DriverDeleteBucket(ctx, req); err != nil {
		t.Fatalf("delete: %v", err)
	}
	err := f.supervisor.Get(ctx, client.ObjectKey{Namespace: testHostingNS, Name: testSupervisorClaimName}, &cosiv1alpha2.BucketClaim{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("claim should be gone, got err=%v", err)
	}
	if _, err := f.p.DriverDeleteBucket(ctx, req); err != nil {
		t.Fatalf("deleting a claim that is already gone must succeed: %v", err)
	}
	_, err = f.p.DriverDeleteBucket(ctx, &cosi.DriverDeleteBucketRequest{BucketId: "other"})
	wantCode(t, err, codes.InvalidArgument)
}

func TestSupervisorError(t *testing.T) {
	long := strings.Repeat("é", maxSupervisorMessage+10)
	tests := []struct {
		name    string
		message *string
		want    string
	}{
		{"passes the message on", ptr.To("no access policy for the object store"),
			"the Supervisor bucket claim reports an error: no access policy for the object store"},
		{"has no message", nil, "the Supervisor bucket claim reports an error"},
		{"has an empty message", ptr.To(""), "the Supervisor bucket claim reports an error"},
		{"cuts a long message at a character", ptr.To(long),
			"the Supervisor bucket claim reports an error: " + strings.Repeat("é", maxSupervisorMessage) + "..."},
	}
	f := newFixture(t, nil, nil)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := f.p.supervisorError("bucket claim", testSupervisorClaimName, &cosiv1alpha2.TimestampedError{Message: tc.message})
			wantCode(t, err, codes.Unavailable)
			if got := status.Convert(err).Message(); got != tc.want {
				t.Fatalf("message = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDriverCreateBucketRejectsAClaimMadeForAnotherRequest(t *testing.T) {
	tests := []struct {
		name                string
		guestExistingBucket string
		change              func(*cosiv1alpha2.BucketClaim)
	}{
		{name: "another class", change: func(c *cosiv1alpha2.BucketClaim) { c.Spec.BucketClassName = "other" }},
		{name: "other protocols", change: func(c *cosiv1alpha2.BucketClaim) { c.Spec.Protocols = nil }},
		{name: "another static source", guestExistingBucket: "bc-33333333-3333-3333-3333-333333333333", change: func(c *cosiv1alpha2.BucketClaim) {
			c.Spec.ExistingBucketName = "bc-55555555-5555-5555-5555-555555555555"
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			existing := readySupervisorClaim()
			tc.change(existing)
			guest := claimWithUID(testGuestUID)
			guest.Spec.ExistingBucketName = tc.guestExistingBucket
			f := newFixture(t, []client.Object{guestBucket(testGuestUID), guest},
				[]client.Object{existing, supervisorBucket(s3Info)})

			resp, err := f.p.DriverCreateBucket(context.Background(), &cosi.DriverCreateBucketRequest{BucketId: testBucketID})
			wantCode(t, err, codes.AlreadyExists)
			if resp != nil {
				t.Fatalf("the bucket of another request was returned: %v", resp)
			}
		})
	}
}

func TestDriverCreateBucketRetriesWhenTheExistingClaimIsGone(t *testing.T) {
	build := func(objs ...client.Object) *fake.ClientBuilder {
		return fake.NewClientBuilder().WithScheme(Scheme()).WithObjects(objs...)
	}
	supervisor := build().WithInterceptorFuncs(interceptor.Funcs{
		Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
			return apierrors.NewAlreadyExists(schema.GroupResource{Resource: "bucketclaims"}, obj.GetName())
		},
	}).Build()
	p, err := NewProvisioner(
		NewGuestClient(build(guestBucket(testGuestUID), claimWithUID(testGuestUID)).Build()),
		ctrlSupervisor{c: supervisor, namespace: testHostingNS},
		config.ClusterIdentity{Namespace: testHostingNS, UID: testClusterUID},
		zap.NewNop().Sugar(),
	)
	if err != nil {
		t.Fatalf("NewProvisioner: %v", err)
	}

	_, err = p.DriverCreateBucket(context.Background(), &cosi.DriverCreateBucketRequest{BucketId: testBucketID})
	wantCode(t, err, codes.Unavailable)
}

func TestDriverGetBucketShowsTheSupervisorError(t *testing.T) {
	failed := readySupervisorClaim()
	failed.Status.Error = &cosiv1alpha2.TimestampedError{Message: ptr.To("no access policy for the object store")}
	f := newFixture(t, nil, []client.Object{failed, supervisorBucket(s3Info)})

	_, err := f.p.DriverGetBucket(context.Background(), &cosi.DriverGetBucketRequest{BucketId: testBucketID})
	wantCode(t, err, codes.Unavailable)
	if got := status.Convert(err).Message(); !strings.Contains(got, "no access policy for the object store") {
		t.Fatalf("message %q does not carry the Supervisor error", got)
	}
}

func TestDriverDeleteBucketWaitsForTheClaimToBeGone(t *testing.T) {
	ctx := context.Background()
	held := readySupervisorClaim()
	held.Finalizers = []string{"test/hold"}
	f := newFixture(t, nil, []client.Object{held})
	req := &cosi.DriverDeleteBucketRequest{BucketId: testBucketID}
	key := client.ObjectKey{Namespace: testHostingNS, Name: testSupervisorClaimName}

	_, err := f.p.DriverDeleteBucket(ctx, req)
	wantCode(t, err, codes.Unavailable)
	got := &cosiv1alpha2.BucketClaim{}
	if err := f.supervisor.Get(ctx, key, got); err != nil || got.DeletionTimestamp.IsZero() {
		t.Fatalf("the claim should be deleting, got err=%v deletionTimestamp=%v", err, got.DeletionTimestamp)
	}

	got.Finalizers = nil
	if err := f.supervisor.Update(ctx, got); err != nil {
		t.Fatalf("release the claim: %v", err)
	}
	if _, err := f.p.DriverDeleteBucket(ctx, req); err != nil {
		t.Fatalf("delete once the claim is gone: %v", err)
	}
}

func TestS3BucketInfoAddressingStyle(t *testing.T) {
	tests := []struct {
		name      string
		style     string
		want      codes.Code
		wantStyle cosi.S3AddressingStyle_Style
	}{
		{name: "path", style: "path", want: codes.OK, wantStyle: cosi.S3AddressingStyle_PATH},
		{name: "virtual", style: "virtual", want: codes.OK, wantStyle: cosi.S3AddressingStyle_VIRTUAL},
		{name: "not published yet", style: "", want: codes.Unavailable},
		{name: "unknown value", style: "dns", want: codes.Internal},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			info := map[string]string{
				string(cosiv1alpha2.BucketInfoVar_S3_BucketName):      "real-bucket",
				string(cosiv1alpha2.BucketInfoVar_S3_AddressingStyle): tc.style,
			}
			got, err := toRPCBucketInfo(supervisorBucket(info))
			wantCode(t, err, tc.want)
			if tc.want == codes.OK && got.GetS3().GetAddressingStyle().GetStyle() != tc.wantStyle {
				t.Fatalf("addressing style = %v, want %v", got.GetS3().GetAddressingStyle().GetStyle(), tc.wantStyle)
			}
		})
	}
}
