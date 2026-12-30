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

package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	cosi "sigs.k8s.io/container-object-storage-interface/proto"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/backend"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/store"
)

type denyingAccessAuthorizer struct{}

func (denyingAccessAuthorizer) Authorize(context.Context, string, map[string]string) error {
	return status.Error(codes.PermissionDenied, "bucket denied")
}

func (denyingAccessAuthorizer) AuthorizeGrant(context.Context, string, []string, map[string]string) error {
	return status.Error(codes.PermissionDenied, "bucket denied")
}

func grantRequest(modes ...cosi.AccessMode_Mode) *cosi.DriverGrantBucketAccessRequest {
	for len(modes) < 3 {
		modes = append(modes, cosi.AccessMode_ANY)
	}
	return &cosi.DriverGrantBucketAccessRequest{
		AccountId:          testUser,
		Protocol:           &cosi.ObjectProtocol{Type: cosi.ObjectProtocol_S3},
		AuthenticationType: &cosi.AuthenticationType{Type: cosi.AuthenticationType_KEY},
		Parameters:         testAccessParameters(),
		Buckets: []*cosi.DriverGrantBucketAccessRequest_AccessRequestedBucket{{
			BucketId:                 testBucket,
			ObjectDataAccessMode:     &cosi.AccessMode{Mode: modes[0]},
			ObjectMetadataAccessMode: &cosi.AccessMode{Mode: modes[1]},
			BucketMetadataAccessMode: &cosi.AccessMode{Mode: modes[2]},
		}},
	}
}

func revokeRequest() *cosi.DriverRevokeBucketAccessRequest {
	return &cosi.DriverRevokeBucketAccessRequest{
		AccountId:          testUser,
		Protocol:           &cosi.ObjectProtocol{Type: cosi.ObjectProtocol_S3},
		AuthenticationType: &cosi.AuthenticationType{Type: cosi.AuthenticationType_KEY},
		Parameters:         testAccessParameters(),
		Buckets: []*cosi.DriverRevokeBucketAccessRequest_AccessedBucket{{
			BucketId: testBucket,
		}},
	}
}

// TestGenerateBucketAccessID verifies phase-one validation and confirms that
// account ID generation does not mutate the backend.
func TestGenerateBucketAccessID(t *testing.T) {
	f := newFixture()
	response, err := f.srv.DriverGenerateBucketAccessId(context.Background(), &cosi.DriverGenerateBucketAccessIdRequest{
		AccountName:        testUser,
		Protocol:           &cosi.ObjectProtocol{Type: cosi.ObjectProtocol_S3},
		AuthenticationType: &cosi.AuthenticationType{Type: cosi.AuthenticationType_KEY},
		Parameters:         testAccessParameters(),
	})
	if err != nil || response.GetAccountId() != testUser {
		t.Fatalf("got %v, %v", response, err)
	}
	if len(f.be.calls) != 0 {
		t.Errorf("phase 1 must not touch the backend: %v", f.be.calls)
	}

	for _, name := range []string{"", "user", "ba-", "ba-UPPER", "ba-a-", "ba-a..b", strings.Repeat("a", 65)} {
		_, err := f.srv.DriverGenerateBucketAccessId(context.Background(), &cosi.DriverGenerateBucketAccessIdRequest{
			AccountName: name,
		})
		wantCode(t, err, codes.InvalidArgument)
	}
	_, err = f.srv.DriverGenerateBucketAccessId(context.Background(), &cosi.DriverGenerateBucketAccessIdRequest{
		AccountName: testUser, AuthenticationType: &cosi.AuthenticationType{Type: cosi.AuthenticationType_SERVICE_ACCOUNT}})
	wantCode(t, err, codes.InvalidArgument)
	_, err = f.srv.DriverGenerateBucketAccessId(context.Background(), &cosi.DriverGenerateBucketAccessIdRequest{
		AccountName: testUser, Parameters: map[string]string{"unsupported": "value"}})
	wantCode(t, err, codes.InvalidArgument)
}

func TestGrantFirstCall(t *testing.T) {
	f := newFixture()
	response, err := f.srv.DriverGrantBucketAccess(context.Background(),
		grantRequest(cosi.AccessMode_READ_WRITE, cosi.AccessMode_READ_WRITE, cosi.AccessMode_READ_ONLY))
	if err != nil {
		t.Fatal(err)
	}

	// The key is created last, after the user and its policy.
	want := []string{
		"CreateUser " + testUser,
		"PutUserPolicy " + testUser,
		"CreateAccessKey " + testUser,
	}
	if !slices.Equal(f.be.calls, want) {
		t.Errorf("calls = %v, want %v", f.be.calls, want)
	}
	s3 := response.GetCredentials().GetS3()
	if s3.GetAccessKeyId() != "AKIA0001" || s3.GetAccessSecretKey() != "secret-0001" {
		t.Errorf("unexpected credentials: %v", s3)
	}
	if len(response.GetBuckets()) != 1 || response.GetBuckets()[0].GetBucketId() != testBucket ||
		response.GetBuckets()[0].GetBucketInfo().GetS3().GetBucketName() != testBucket {
		t.Errorf("unexpected buckets: %v", response.GetBuckets())
	}
	if stored := f.creds.data[testUser]; stored.AccessKeyID != "AKIA0001" {
		t.Errorf("credential was not stored: %v", stored)
	}
	if stored := f.creds.data[testUser]; stored.GrantFingerprint == "" {
		t.Error("grant fingerprint was not stored")
	}
	for _, action := range []string{"s3:PutObject", "s3:DeleteObject", "s3:ListBucket", "s3:GetBucketTagging"} {
		if !strings.Contains(f.be.users[testUser].policy, action) {
			t.Errorf("policy lacks %s: %s", action, f.be.users[testUser].policy)
		}
	}
}

func TestGrantMultipleBucketsReturnsOnlyRequestedBuckets(t *testing.T) {
	f := newFixture()
	f.be.buckets[testBucket2] = true
	req := grantRequest(cosi.AccessMode_READ_WRITE)
	req.Buckets = append(req.Buckets, &cosi.DriverGrantBucketAccessRequest_AccessRequestedBucket{
		BucketId:                 testBucket2,
		ObjectDataAccessMode:     &cosi.AccessMode{Mode: cosi.AccessMode_READ_ONLY},
		ObjectMetadataAccessMode: &cosi.AccessMode{Mode: cosi.AccessMode_ANY},
		BucketMetadataAccessMode: &cosi.AccessMode{Mode: cosi.AccessMode_ANY},
	})

	response, err := f.srv.DriverGrantBucketAccess(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(response.GetBuckets()) != 2 || response.GetBuckets()[0].GetBucketId() != testBucket ||
		response.GetBuckets()[1].GetBucketId() != testBucket2 {
		t.Fatalf("unexpected granted buckets: %v", response.GetBuckets())
	}
	policy := f.be.users[testUser].policy
	for _, bucket := range []string{testBucket, testBucket2} {
		if !strings.Contains(policy, "arn:aws:s3:::"+bucket) {
			t.Errorf("policy does not contain requested bucket %q: %s", bucket, policy)
		}
	}
	if strings.Contains(policy, "arn:aws:s3:::*") {
		t.Errorf("policy must not contain a cross-bucket wildcard: %s", policy)
	}
}

func TestGrantRepeatReturnsStoredKey(t *testing.T) {
	f := newFixture()
	first, err := f.srv.DriverGrantBucketAccess(context.Background(), grantRequest(cosi.AccessMode_READ_WRITE))
	if err != nil {
		t.Fatal(err)
	}

	f.be.calls = nil

	second, err := f.srv.DriverGrantBucketAccess(context.Background(), grantRequest(cosi.AccessMode_READ_WRITE))
	if err != nil {
		t.Fatal(err)
	}
	if first.GetCredentials().GetS3().GetAccessKeyId() != second.GetCredentials().GetS3().GetAccessKeyId() ||
		first.GetCredentials().GetS3().GetAccessSecretKey() != second.GetCredentials().GetS3().GetAccessSecretKey() {
		t.Error("a repeat grant must return the same key")
	}
	if f.be.count("CreateAccessKey") != 0 || f.be.count("CreateUser") != 0 {
		t.Errorf("a repeat grant must not mint anything: %v", f.be.calls)
	}
	if f.be.count("PutUserPolicy") != 0 {
		t.Errorf("an unchanged repeat grant must not rewrite the policy: %v", f.be.calls)
	}
	if f.be.policyGets != 1 {
		t.Errorf("a repeat grant must compare the existing policy once, got %d reads", f.be.policyGets)
	}
	if f.be.probes != 2 {
		t.Errorf("a repeat grant must preserve credential probing, got %d probes", f.be.probes)
	}
	if len(f.be.users[testUser].keys) != 1 {
		t.Errorf("want exactly one key, got %d", len(f.be.users[testUser].keys))
	}
}

func TestGrantRepeatRestoresChangedPolicy(t *testing.T) {
	f := newFixture()
	if _, err := f.srv.DriverGrantBucketAccess(context.Background(), grantRequest(cosi.AccessMode_READ_WRITE)); err != nil {
		t.Fatal(err)
	}

	// Someone edits the policy outside COSI.
	f.be.users[testUser].policy = "tampered"
	f.be.calls = nil

	if _, err := f.srv.DriverGrantBucketAccess(context.Background(), grantRequest(cosi.AccessMode_READ_WRITE)); err != nil {
		t.Fatal(err)
	}
	if f.be.count("PutUserPolicy") != 1 {
		t.Errorf("a changed repeat grant must restore the policy: %v", f.be.calls)
	}
	if f.be.users[testUser].policy == "tampered" {
		t.Error("the changed policy was not restored")
	}
}

func TestGrantRepeatRemovesStrayKeys(t *testing.T) {
	f := newFixture()
	if _, err := f.srv.DriverGrantBucketAccess(context.Background(), grantRequest(cosi.AccessMode_READ_WRITE)); err != nil {
		t.Fatal(err)
	}
	f.be.users[testUser].keys["AKIASTRAY"] = "stray-secret"
	f.be.calls = nil

	if _, err := f.srv.DriverGrantBucketAccess(context.Background(), grantRequest(cosi.AccessMode_READ_WRITE)); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.be.users[testUser].keys["AKIASTRAY"]; ok {
		t.Error("a repeat grant must remove an unowned key")
	}
	if len(f.be.users[testUser].keys) != 1 {
		t.Errorf("want exactly one key, got %d", len(f.be.users[testUser].keys))
	}
	if f.be.count("CreateAccessKey") != 0 {
		t.Errorf("a repeat grant must not mint a key: %v", f.be.calls)
	}
}

func TestGrantRejectsIncompatibleRepeat(t *testing.T) {
	f := newFixture()
	if _, err := f.srv.DriverGrantBucketAccess(context.Background(), grantRequest(cosi.AccessMode_READ_WRITE)); err != nil {
		t.Fatal(err)
	}
	f.be.calls = nil

	_, err := f.srv.DriverGrantBucketAccess(context.Background(), grantRequest(cosi.AccessMode_READ_ONLY))
	wantCode(t, err, codes.AlreadyExists)
	if len(f.be.calls) != 0 {
		t.Errorf("incompatible repeat must not mutate the backend: %v", f.be.calls)
	}
}

func TestGrantResumesAfterCrash(t *testing.T) {
	// The driver crashed after CreateAccessKey and before storing it: the user has a
	// key that nobody holds, and nothing is stored.
	f := newFixture()
	f.be.users[testUser] = &fakeUser{keys: map[string]string{"AKIASTRAY": "stray-secret"}}

	response, err := f.srv.DriverGrantBucketAccess(context.Background(), grantRequest(cosi.AccessMode_READ_ONLY))
	if err != nil {
		t.Fatal(err)
	}
	keys := f.be.users[testUser].keys
	if _, ok := keys["AKIASTRAY"]; ok {
		t.Error("the stray key must be deleted")
	}
	if len(keys) != 1 || keys[response.GetCredentials().GetS3().GetAccessKeyId()] == "" {
		t.Errorf("want exactly the new key, got %v", keys)
	}
}

func TestGrantReissuesWhenStoredKeyIsGone(t *testing.T) {
	f := newFixture()
	if _, err := f.srv.DriverGrantBucketAccess(context.Background(), grantRequest()); err != nil {
		t.Fatal(err)
	}
	// The object store lost its state (a metadata restore): the stored key is no longer listed.
	f.be.users = map[string]*fakeUser{}

	response, err := f.srv.DriverGrantBucketAccess(context.Background(), grantRequest())
	if err != nil {
		t.Fatal(err)
	}
	if response.GetCredentials().GetS3().GetAccessKeyId() != "AKIA0002" {
		t.Errorf("want a new key, got %v", response.GetCredentials().GetS3())
	}
	if f.creds.data[testUser].AccessKeyID != "AKIA0002" {
		t.Error("the store must hold the new key")
	}
}

func TestGrantProbeWaitsForPropagation(t *testing.T) {
	f := newFixture()
	f.be.probeBad = 3
	if _, err := f.srv.DriverGrantBucketAccess(context.Background(), grantRequest()); err != nil {
		t.Fatal(err)
	}
	if f.be.probes != 4 {
		t.Errorf("probes = %d, want 4", f.be.probes)
	}
}

func TestGrantProbeTimeoutThenRetryMintsNoSecondKey(t *testing.T) {
	f := newFixture()
	f.be.probeBad = 1 << 30
	_, err := f.srv.DriverGrantBucketAccess(context.Background(), grantRequest())
	wantCode(t, err, codes.Unavailable)
	if _, ok := f.creds.data[testUser]; !ok {
		t.Fatal("the key must stay stored after a probe timeout")
	}

	f.be.probeBad = 0
	response, err := f.srv.DriverGrantBucketAccess(context.Background(), grantRequest())
	if err != nil {
		t.Fatal(err)
	}
	if f.be.count("CreateAccessKey") != 1 || len(f.be.users[testUser].keys) != 1 {
		t.Errorf("the retry must reuse the stored key: %v", f.be.calls)
	}
	if response.GetCredentials().GetS3().GetAccessKeyId() != "AKIA0001" {
		t.Errorf("unexpected key: %v", response.GetCredentials().GetS3())
	}
}

func TestGrantWriteOnlyAcceptsAccessDeniedProbe(t *testing.T) {
	// A write-only user may not list, so the probe's AccessDenied still proves the key
	// knows the key.
	f := newFixture()
	f.be.probeErr = backend.ErrAccessDenied
	if _, err := f.srv.DriverGrantBucketAccess(context.Background(), grantRequest(cosi.AccessMode_WRITE_ONLY)); err != nil {
		t.Fatal(err)
	}

	// A user that may list must not pass on AccessDenied: its policy has not arrived.
	f = newFixture()
	f.be.probeErr = backend.ErrAccessDenied
	_, err := f.srv.DriverGrantBucketAccess(context.Background(), grantRequest(cosi.AccessMode_READ_ONLY))
	wantCode(t, err, codes.Unavailable)
}

func TestGrantStoreFailureRemovesTheKey(t *testing.T) {
	f := newFixture()
	f.creds.putErr = errors.New("apiserver down")
	_, err := f.srv.DriverGrantBucketAccess(context.Background(), grantRequest())
	wantCode(t, err, codes.Unavailable)
	if len(f.be.users[testUser].keys) != 0 {
		t.Error("a key that was never stored must not linger")
	}
}

func TestGrantMissingBucketCreatesNoUser(t *testing.T) {
	f := newFixture()
	delete(f.be.buckets, testBucket)
	_, err := f.srv.DriverGrantBucketAccess(context.Background(), grantRequest())
	wantCode(t, err, codes.NotFound)
	if len(f.be.users) != 0 {
		t.Error("no user may be created for a missing bucket")
	}
}

func TestGrantRejectsUnauthorizedBucket(t *testing.T) {
	f := newFixture()
	f.srv.authorizer = denyingAccessAuthorizer{}

	_, err := f.srv.DriverGrantBucketAccess(context.Background(), grantRequest())
	wantCode(t, err, codes.PermissionDenied)
	if len(f.be.users) != 0 {
		t.Error("an unauthorized grant must not create a backend user")
	}
}

func TestGrantRejectsBadRequests(t *testing.T) {
	f := newFixture()
	// These cases all validate request shape before backend mutation; every
	// invalid request must return InvalidArgument and create no user.
	cases := map[string]func(*cosi.DriverGrantBucketAccessRequest){
		"service account": func(r *cosi.DriverGrantBucketAccessRequest) {
			r.AuthenticationType.Type = cosi.AuthenticationType_SERVICE_ACCOUNT
		},
		"unknown auth": func(r *cosi.DriverGrantBucketAccessRequest) {
			r.AuthenticationType.Type = cosi.AuthenticationType_UNKNOWN
		},
		"bad user prefix": func(r *cosi.DriverGrantBucketAccessRequest) { r.AccountId = "user-0a1b" },
		"uppercase user":  func(r *cosi.DriverGrantBucketAccessRequest) { r.AccountId = "ba-ABC" },
		"user too long":   func(r *cosi.DriverGrantBucketAccessRequest) { r.AccountId = "ba-" + strings.Repeat("a", 62) },
		"unknown parameter": func(r *cosi.DriverGrantBucketAccessRequest) {
			r.Parameters = map[string]string{"acl": "public-read"}
		},
		"no buckets": func(r *cosi.DriverGrantBucketAccessRequest) { r.Buckets = nil },
		"duplicate bucket": func(r *cosi.DriverGrantBucketAccessRequest) {
			r.Buckets = append(r.Buckets, r.Buckets[0])
		},
		"unknown mode": func(r *cosi.DriverGrantBucketAccessRequest) {
			r.Buckets[0].ObjectDataAccessMode.Mode = cosi.AccessMode_UNKNOWN
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			req := grantRequest()
			mutate(req)
			_, err := f.srv.DriverGrantBucketAccess(context.Background(), req)
			wantCode(t, err, codes.InvalidArgument)
			if len(f.be.users) != 0 {
				t.Errorf("a rejected request must create nothing: %v", f.be.calls)
			}
		})
	}
}

func TestGrantStoreNotReady(t *testing.T) {
	f := newFixture()
	f.prov.err = fmt.Errorf("secret svc-cosi: %w", store.ErrNotFound)
	_, err := f.srv.DriverGrantBucketAccess(context.Background(), grantRequest())
	wantCode(t, err, codes.Unavailable)

	f.prov.err = fmt.Errorf("secret svc-cosi is missing [akey]: %w", store.ErrNotReady)
	_, err = f.srv.DriverGrantBucketAccess(context.Background(), grantRequest())
	wantCode(t, err, codes.Unavailable)
}

func TestGrantLimitExceeded(t *testing.T) {
	f := newFixture()
	f.prov.backend = &limitBackend{fakeBackend: f.be}
	_, err := f.srv.DriverGrantBucketAccess(context.Background(), grantRequest())
	wantCode(t, err, codes.ResourceExhausted)
}

type limitBackend struct{ *fakeBackend }

func (limitBackend) CreateUser(context.Context, string) error { return backend.ErrLimitExceeded }

func TestRevoke(t *testing.T) {
	f := newFixture()
	if _, err := f.srv.DriverGrantBucketAccess(context.Background(), grantRequest()); err != nil {
		t.Fatal(err)
	}
	f.be.calls = nil

	revoke := revokeRequest()
	revoke.Parameters["quota"] = "100Gi"
	if _, err := f.srv.DriverRevokeBucketAccess(context.Background(), revoke); err != nil {
		t.Fatal(err)
	}
	// The user goes last.
	want := []string{
		"DeleteAccessKey " + testUser + " AKIA0001",
		"DeleteUserPolicy " + testUser,
		"DeleteUser " + testUser,
	}
	if !slices.Equal(f.be.calls, want) {
		t.Errorf("calls = %v, want %v", f.be.calls, want)
	}
	if len(f.be.users) != 0 {
		t.Error("the user must be gone")
	}
	if _, ok := f.creds.data[testUser]; ok {
		t.Error("the stored credential must be gone")
	}

	// A repeat finds nothing and still succeeds.
	if _, err := f.srv.DriverRevokeBucketAccess(context.Background(), revokeRequest()); err != nil {
		t.Fatalf("revoking a revoked access must succeed: %v", err)
	}
}

func TestRevokeHalfGoneUser(t *testing.T) {
	f := newFixture()
	// A user with a key and no policy: a grant that crashed after CreateAccessKey.
	f.be.users[testUser] = &fakeUser{keys: map[string]string{"AKIAHALF": "x"}}
	f.creds.data[testUser] = store.Credential{AccessKeyID: "AKIAHALF", SecretKey: "x"}

	if _, err := f.srv.DriverRevokeBucketAccess(context.Background(), revokeRequest()); err != nil {
		t.Fatal(err)
	}
	if len(f.be.users) != 0 || len(f.creds.data) != 0 {
		t.Error("everything must be removed")
	}
}

func TestRevokeDoesNotRequireCurrentBucketAuthorization(t *testing.T) {
	f := newFixture()
	if _, err := f.srv.DriverGrantBucketAccess(context.Background(), grantRequest()); err != nil {
		t.Fatal(err)
	}

	// A policy can be removed before the BucketAccess is deleted. Revoke must
	// still clean up the backend user and stored credential rather than leaking them.
	f.srv.authorizer = denyingAccessAuthorizer{}
	if _, err := f.srv.DriverRevokeBucketAccess(context.Background(), revokeRequest()); err != nil {
		t.Fatalf("revoke must not depend on current authorization: %v", err)
	}
	if len(f.be.users) != 0 {
		t.Error("the backend user must be removed")
	}
	if _, ok := f.creds.data[testUser]; ok {
		t.Error("the stored credential must be removed")
	}
}

func TestRevokeWhenObjectStoreIsGone(t *testing.T) {
	f := newFixture()
	f.creds.data[testUser] = store.Credential{AccessKeyID: "AKIA0001", SecretKey: "x"}
	f.prov.err = fmt.Errorf("secret svc-cosi: %w", store.ErrNotFound)

	_, err := f.srv.DriverRevokeBucketAccess(context.Background(), revokeRequest())
	wantCode(t, err, codes.Unavailable)
	if _, ok := f.creds.data[testUser]; !ok {
		t.Fatal("the stored credential must stay until backend access is available")
	}
}

func TestRevokeFailsOnBackendError(t *testing.T) {
	// An unreachable ObjectStore is not a gone one: revoke must fail and be retried.
	f := newFixture()
	f.prov.err = errors.New("dial tcp: connection refused")
	f.creds.data[testUser] = store.Credential{AccessKeyID: "AKIA0001", SecretKey: "x"}

	_, err := f.srv.DriverRevokeBucketAccess(context.Background(), revokeRequest())
	wantCode(t, err, codes.Unavailable)
	if len(f.creds.data) != 1 {
		t.Error("the stored credential must stay until the user is really gone")
	}
}

func TestRevokeRejectsBadRequests(t *testing.T) {
	f := newFixture()
	cases := map[string]func(*cosi.DriverRevokeBucketAccessRequest){
		"bad account": func(req *cosi.DriverRevokeBucketAccessRequest) {
			req.AccountId = "not-a-ba-user"
		},
		"no buckets": func(req *cosi.DriverRevokeBucketAccessRequest) {
			req.Buckets = nil
		},
		"bad bucket": func(req *cosi.DriverRevokeBucketAccessRequest) {
			req.Buckets[0].BucketId = "bad_bucket"
		},
		"duplicate bucket": func(req *cosi.DriverRevokeBucketAccessRequest) {
			req.Buckets = append(req.Buckets, req.Buckets[0])
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			req := revokeRequest()
			mutate(req)
			_, err := f.srv.DriverRevokeBucketAccess(context.Background(), req)
			wantCode(t, err, codes.InvalidArgument)
		})
	}
}

func TestKeyedMutexSerializesPerKey(t *testing.T) {
	var k keyedMutex
	unlock, err := k.lockContext(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	acquired := make(chan struct{})
	done := make(chan struct{})
	go func() {
		release, err := k.lockContext(context.Background(), "a")
		if err != nil {
			close(done)
			return
		}
		close(acquired)
		release()
		close(done)
	}()

	select {
	case <-acquired:
		t.Fatal("the second lock on the same key must wait")
	case <-time.After(20 * time.Millisecond):
	}
	other := k.lock("b") // a different key is not blocked
	other()

	unlock()
	select {
	case <-acquired:
		<-done
	case <-time.After(time.Second):
		t.Fatal("the second lock must proceed once the first is released")
	}
	if len(k.locks) != 0 {
		t.Errorf("locks must be cleaned up, %d left", len(k.locks))
	}
}

func TestKeyedMutexCanceledWaiterDoesNotBlockFutureAcquisition(t *testing.T) {
	var k keyedMutex
	unlock, err := k.lockContext(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	waiterErr := make(chan error, 1)
	go func() {
		_, err := k.lockContext(ctx, "a")
		waiterErr <- err
	}()

	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case err := <-waiterErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled waiter error = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled waiter did not return")
	}

	unlock()
	acquired, err := k.lockContext(context.Background(), "a")
	if err != nil {
		t.Fatalf("future acquisition failed after canceled waiter: %v", err)
	}
	acquired()
	if len(k.locks) != 0 {
		t.Errorf("locks must be cleaned up, %d left", len(k.locks))
	}
}

func TestSamePolicyIgnoresOrderAndResourceShape(t *testing.T) {
	a := `{"Version":"2012-10-17","Statement":[{"Sid":"S0","Effect":"Allow","Action":["s3:GetObject","s3:PutObject"],"Resource":"arn:aws:s3:::b/*"}]}`
	b := `{"Statement":[{"Resource":["arn:aws:s3:::b/*"],"Effect":"Allow","Sid":"S0","Action":["s3:PutObject","s3:GetObject"]}],"Version":"2012-10-17"}`
	if !samePolicy(a, b) {
		t.Error("equivalent documents must compare equal")
	}
	c := `{"Version":"2012-10-17","Statement":[{"Sid":"S0","Effect":"Allow","Action":["s3:GetObject"],"Resource":"arn:aws:s3:::b/*"}]}`
	if samePolicy(a, c) {
		t.Error("different actions must compare different")
	}
}

func TestSamePolicyFailsClosedForUnknownStatementFields(t *testing.T) {
	want := `{"Version":"2012-10-17","Statement":[{"Sid":"S0","Effect":"Allow","Action":["s3:GetObject"],"Resource":"arn:aws:s3:::b/*"}]}`
	withCondition := `{"Version":"2012-10-17","Statement":[{"Sid":"S0","Effect":"Allow","Action":["s3:GetObject"],"Resource":"arn:aws:s3:::b/*","Condition":{"StringEquals":{"s3:prefix":"private/"}}}]}`
	withNotAction := `{"Version":"2012-10-17","Statement":[{"Sid":"S0","Effect":"Allow","NotAction":["s3:DeleteObject"],"Resource":"arn:aws:s3:::b/*"}]}`
	if samePolicy(want, withCondition) || samePolicy(want, withNotAction) {
		t.Fatal("unknown policy statement fields must force a policy rewrite")
	}
}
