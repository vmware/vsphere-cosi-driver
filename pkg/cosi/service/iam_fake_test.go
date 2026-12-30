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
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"

	cosi "sigs.k8s.io/container-object-storage-interface/proto"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/backend"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/store"
	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
	iamfake "sigs.k8s.io/vsphere-cosi-driver/test/fakes/iam"
)

const (
	iamFakeAdminKey    = "SVCCOSIKEYFORTESTS001"
	iamFakeAdminSecret = "svc-cosi-secret-for-tests"
	// missingBucket is a bucket the S3 stub reports as absent.
	missingBucket = "bc-99999999-0000-0000-0000-000000000000"
)

// newS3Stub answers the two S3 calls the grant path makes: HeadBucket, which checks
// that a bucket exists, and ListObjectsV2, which is the probe. Every bucket exists
// except the ones named in missing.
func newS3Stub(t *testing.T, missing ...string) *httptest.Server {
	t.Helper()
	absent := map[string]bool{}
	for _, b := range missing {
		absent[b] = true
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bucket, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		switch {
		case r.Method == http.MethodHead:
			if absent[bucket] {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
			if absent[bucket] {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `<Error><Code>NoSuchBucket</Code><Message>missing</Message></Error>`)
				return
			}
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>`+
				`<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`+
				`<Name>`+bucket+`</Name><KeyCount>0</KeyCount><MaxKeys>1</MaxKeys>`+
				`<IsTruncated>false</IsTruncated></ListBucketResult>`)
		default:
			http.Error(w, "unexpected S3 request in an IAM test", http.StatusInternalServerError)
		}
	}))
	t.Cleanup(ts.Close)
	return ts
}

// iamFixture is the driver with its real SDK backend, pointed at an IAM fake. The
// in-memory fakeBackend used by the other service tests is not involved.
type iamFixture struct {
	iam   *iamfake.Server
	admin *iam.Client // out-of-band IAM access, to set up and inspect state
	creds *fakeCreds
	srv   *ProvisionerServer
}

func newIAMFixture(t *testing.T, iamOpts ...iamfake.Option) *iamFixture {
	t.Helper()
	opts := append([]iamfake.Option{iamfake.WithAdminCredentials(iamFakeAdminKey, iamFakeAdminSecret)}, iamOpts...)
	iamServer := iamfake.New(t, opts...)
	s3 := newS3Stub(t, missingBucket)

	be, err := backend.NewObjectStoreBackend(&store.ServiceConfig{
		AccessKey:   iamFakeAdminKey,
		SecretKey:   iamFakeAdminSecret,
		IAMEndpoint: iamServer.URL(),
		S3Endpoint:  s3.URL,
		Region:      "us-east-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	creds := &fakeCreds{data: map[string]store.Credential{}}
	prov := &fakeProvider{backend: be}
	srv := NewProvisionerServer(zap.NewNop().Sugar(), prov, creds,
		WithProbeTimeout(time.Second), WithProbeInterval(time.Millisecond))
	return &iamFixture{
		iam:   iamServer,
		admin: iamServer.SDKClient(iamFakeAdminKey, iamFakeAdminSecret),
		creds: creds,
		srv:   srv,
	}
}

// grantOK runs a grant and returns the access key ID it handed back.
func (fx *iamFixture) grantOK(t *testing.T, req *cosi.DriverGrantBucketAccessRequest) string {
	t.Helper()
	resp, err := fx.srv.DriverGrantBucketAccess(context.Background(), req)
	if err != nil {
		t.Fatalf("grant: %v", err)
	}
	return resp.GetCredentials().GetS3().GetAccessKeyId()
}

func (fx *iamFixture) createIAMUser(t *testing.T, name string) {
	t.Helper()
	if _, err := fx.admin.CreateUser(context.Background(), &iam.CreateUserInput{UserName: aws.String(name)}); err != nil {
		t.Fatal(err)
	}
}

func (fx *iamFixture) createIAMKey(t *testing.T, user string) string {
	t.Helper()
	out, err := fx.admin.CreateAccessKey(context.Background(), &iam.CreateAccessKeyInput{UserName: aws.String(user)})
	if err != nil {
		t.Fatal(err)
	}
	return aws.ToString(out.AccessKey.AccessKeyId)
}

// TestGrantAndRevokeKeepIAMAndStoreInStep checks the driver's view and IAM's view after a
// grant and again after a revoke.
func TestGrantAndRevokeKeepIAMAndStoreInStep(t *testing.T) {
	ctx := context.Background()
	fx := newIAMFixture(t)

	resp, err := fx.srv.DriverGrantBucketAccess(ctx,
		grantRequest(cosi.AccessMode_READ_WRITE, cosi.AccessMode_READ_WRITE, cosi.AccessMode_READ_ONLY))
	if err != nil {
		t.Fatal(err)
	}
	keyID := resp.GetCredentials().GetS3().GetAccessKeyId()
	secret := resp.GetCredentials().GetS3().GetAccessSecretKey()

	if got := fx.iam.Users(); !slices.Equal(got, []string{testUser}) {
		t.Fatalf("IAM users = %v, want [%s]", got, testUser)
	}
	if got := fx.iam.PolicyNames(testUser); !slices.Equal(got, []string{cositypes.AccessPolicyName}) {
		t.Fatalf("IAM policies = %v", got)
	}
	if got := fx.iam.AccessKeyIDs(testUser); !slices.Equal(got, []string{keyID}) {
		t.Fatalf("IAM keys = %v, want [%s]", got, keyID)
	}
	if status, _ := fx.iam.AccessKeyStatus(keyID); status != "Active" {
		t.Fatalf("key status = %q, want Active", status)
	}
	stored := fx.creds.data[testUser]
	if stored.AccessKeyID != keyID || stored.SecretKey != secret {
		t.Fatalf("stored credential %+v does not match the one returned", stored)
	}
	if doc, ok := fx.iam.Policy(testUser, cositypes.AccessPolicyName); !ok || !strings.Contains(doc, "s3:PutObject") {
		t.Fatalf("stored policy lacks s3:PutObject: %q", doc)
	}

	if _, err := fx.srv.DriverRevokeBucketAccess(ctx, revokeRequest()); err != nil {
		t.Fatal(err)
	}
	if got := fx.iam.Users(); len(got) != 0 {
		t.Fatalf("IAM users after revoke = %v", got)
	}
	if _, ok := fx.creds.data[testUser]; ok {
		t.Fatal("stored credential survived the revoke")
	}
}

// TestFakeIAMGrantUsesSecretCredentialStore exercises the real IAM SDK backend
// with Kubernetes Secret-backed service configuration and workload credentials.
// Repeated grants must resolve the stored access Secret directly.
func TestFakeIAMGrantUsesSecretCredentialStore(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const namespace = cositypes.DefaultNamespace
	iamServer := iamfake.New(t, iamfake.WithAdminCredentials(iamFakeAdminKey, iamFakeAdminSecret))
	s3 := newS3Stub(t)
	serviceName, err := store.ServiceSecretName("team-a", "store-a", "")
	if err != nil {
		t.Fatal(err)
	}
	client := k8sfake.NewSimpleClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: serviceName, Namespace: namespace},
		Data: map[string][]byte{
			cositypes.ServiceKeyAccessKey:   []byte(iamFakeAdminKey),
			cositypes.ServiceKeySecretKey:   []byte(iamFakeAdminSecret),
			cositypes.ServiceKeyIAMEndpoint: []byte(iamServer.URL()),
			cositypes.ServiceKeyS3Endpoint:  []byte(s3.URL),
			cositypes.ServiceKeyRegion:      []byte("us-east-1"),
		},
	})
	credentialStore := store.NewSecretCredentialStore(client.CoreV1().Secrets(namespace))
	provider := backend.NewProvider(store.NewServiceSecretResolver(client.CoreV1().Secrets(namespace)))
	server := NewProvisionerServer(zap.NewNop().Sugar(), provider, credentialStore,
		WithProbeTimeout(time.Second), WithProbeInterval(time.Millisecond))

	first, err := server.DriverGrantBucketAccess(ctx, grantRequest())
	if err != nil {
		t.Fatalf("first grant: %v", err)
	}
	userSecretName := cositypes.CredentialSecretPrefix + testUser
	secret, err := client.CoreV1().Secrets(namespace).Get(ctx, userSecretName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get credential Secret: %v", err)
	}
	if string(secret.Data[cositypes.CredentialKeyAccessKey]) != first.GetCredentials().GetS3().GetAccessKeyId() ||
		string(secret.Data[cositypes.CredentialKeySecretKey]) != first.GetCredentials().GetS3().GetAccessSecretKey() {
		t.Fatal("credential Secret does not match the IAM credential returned")
	}
	second, err := server.DriverGrantBucketAccess(ctx, grantRequest())
	if err != nil {
		t.Fatalf("repeat grant: %v", err)
	}
	if second.GetCredentials().GetS3().GetAccessKeyId() != first.GetCredentials().GetS3().GetAccessKeyId() ||
		!slices.Equal(iamServer.AccessKeyIDs(testUser), []string{first.GetCredentials().GetS3().GetAccessKeyId()}) {
		t.Fatalf("repeat grant failed to reuse direct-read credential; keys=%v", iamServer.AccessKeyIDs(testUser))
	}

	if _, err := server.DriverRevokeBucketAccess(ctx, revokeRequest()); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if _, err := client.CoreV1().Secrets(namespace).Get(ctx, userSecretName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("credential Secret after revoke = %v, want NotFound", err)
	}
	if got := iamServer.AccessKeyIDs(testUser); len(got) != 0 {
		t.Fatalf("IAM keys after revoke = %v", got)
	}
}

// TestRepeatGrantReusesTheKeyInIAM checks that a repeated grant does not add a key.
// IAM allows two keys per user, so a leaked second key would hide behind the quota.
func TestRepeatGrantReusesTheKeyInIAM(t *testing.T) {
	fx := newIAMFixture(t)
	first := fx.grantOK(t, grantRequest())
	second := fx.grantOK(t, grantRequest())

	if first != second {
		t.Fatalf("repeat grant issued %s, want the stored %s", second, first)
	}
	if got := fx.iam.AccessKeyIDs(testUser); !slices.Equal(got, []string{first}) {
		t.Fatalf("IAM keys = %v, want exactly [%s]", got, first)
	}
}

// TestGrantClearsStrayKeysBeforeIssuing covers a user that already holds both of its
// allowed keys while the store knows nothing about them. The grant has to clear them
// first, or CreateAccessKey hits the quota.
func TestGrantClearsStrayKeysBeforeIssuing(t *testing.T) {
	fx := newIAMFixture(t)
	fx.createIAMUser(t, testUser)
	strayA := fx.createIAMKey(t, testUser)
	strayB := fx.createIAMKey(t, testUser)

	keyID := fx.grantOK(t, grantRequest())

	got := fx.iam.AccessKeyIDs(testUser)
	if !slices.Equal(got, []string{keyID}) {
		t.Fatalf("IAM keys = %v, want only the new key %s", got, keyID)
	}
	if slices.Contains([]string{strayA, strayB}, keyID) {
		t.Fatal("the new key reused a stray")
	}
}

// TestGrantReissuesWhenTheStoredKeyIsGoneFromIAM covers a key removed behind the
// driver's back. The driver should mint a replacement and store it.
func TestGrantReissuesWhenTheStoredKeyIsGoneFromIAM(t *testing.T) {
	ctx := context.Background()
	fx := newIAMFixture(t)
	first := fx.grantOK(t, grantRequest())

	if _, err := fx.admin.DeleteAccessKey(ctx, &iam.DeleteAccessKeyInput{
		UserName: aws.String(testUser), AccessKeyId: aws.String(first),
	}); err != nil {
		t.Fatal(err)
	}

	second := fx.grantOK(t, grantRequest())
	if second == first {
		t.Fatal("the removed key was handed out again")
	}
	if got := fx.iam.AccessKeyIDs(testUser); !slices.Equal(got, []string{second}) {
		t.Fatalf("IAM keys = %v, want [%s]", got, second)
	}
	if stored := fx.creds.data[testUser]; stored.AccessKeyID != second {
		t.Fatalf("stored key = %s, want %s", stored.AccessKeyID, second)
	}
}

// TestRevokeFinishesAHalfDeletedUser covers a user that exists in IAM with no policy and
// no key, and no stored credential. Revoke has to finish the job.
func TestRevokeFinishesAHalfDeletedUser(t *testing.T) {
	ctx := context.Background()
	fx := newIAMFixture(t)
	fx.createIAMUser(t, testUser)

	if _, err := fx.srv.DriverRevokeBucketAccess(ctx, revokeRequest()); err != nil {
		t.Fatalf("revoke of a half-deleted user: %v", err)
	}
	if fx.iam.HasUser(testUser) {
		t.Fatal("user still exists after revoke")
	}
}

// TestGrantForMissingBucketCreatesNothingInIAM checks that the bucket check runs before
// anything is created in IAM.
func TestGrantForMissingBucketCreatesNothingInIAM(t *testing.T) {
	ctx := context.Background()
	fx := newIAMFixture(t)
	req := grantRequest()
	req.Buckets[0].BucketId = missingBucket

	_, err := fx.srv.DriverGrantBucketAccess(ctx, req)
	wantCode(t, err, codes.NotFound)
	if got := fx.iam.Users(); len(got) != 0 {
		t.Fatalf("IAM users after rejected grant = %v", got)
	}
}

// TestGrantOverTheInlinePolicyQuotaIssuesNoKey checks an invariant the grant relies on:
// a key never exists without its policy. When the policy is refused for size, the
// grant must fail with no key issued.
func TestGrantOverTheInlinePolicyQuotaIssuesNoKey(t *testing.T) {
	ctx := context.Background()
	fx := newIAMFixture(t)

	req := grantRequest()
	req.Buckets = nil
	for i := range 40 {
		req.Buckets = append(req.Buckets, &cosi.DriverGrantBucketAccessRequest_AccessRequestedBucket{
			BucketId:                 fmt.Sprintf("bc-%08x-0000-0000-0000-%012x", i, i),
			ObjectDataAccessMode:     &cosi.AccessMode{Mode: cosi.AccessMode_READ_WRITE},
			ObjectMetadataAccessMode: &cosi.AccessMode{Mode: cosi.AccessMode_READ_WRITE},
			BucketMetadataAccessMode: &cosi.AccessMode{Mode: cosi.AccessMode_READ_ONLY},
		})
	}

	_, err := fx.srv.DriverGrantBucketAccess(ctx, req)
	wantCode(t, err, codes.ResourceExhausted)
	if !strings.Contains(err.Error(), "PolicySize") {
		t.Fatalf("error does not name the policy quota: %v", err)
	}
	if keys := fx.iam.AccessKeyIDs(testUser); len(keys) != 0 {
		t.Fatalf("keys issued for a grant whose policy was refused: %v", keys)
	}
	if _, ok := fx.creds.data[testUser]; ok {
		t.Fatal("a credential was stored for a refused grant")
	}
}
