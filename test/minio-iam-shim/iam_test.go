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

package main

import (
	"context"
	"errors"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/smithy-go"

	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/backend"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/store"
	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
)

const (
	rootUser   = "minioadmin"
	rootSecret = "minioadmin123"
	testUser   = "ba-0b6d2c4e-7c1f-4c1e-9d1a-3f5e2a1b9c8d"
	otherUser  = "ba-5f1e9a2b-3c4d-4e5f-8a9b-0c1d2e3f4a5b"

	readDocument  = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:GetObject"],"Resource":"arn:aws:s3:::bc-a/*"}]}`
	writeDocument = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:PutObject"],"Resource":"arn:aws:s3:::bc-a/*"}]}`
)

// shimFixture serves the shim over a fakeAdmin and calls it through the driver's own
// backend client, so every request is encoded and every reply decoded as the driver does.
type shimFixture struct {
	admin   *fakeAdmin
	backend backend.ObjectStoreBackend
	url     string
}

// newShimFixture starts a shim whose caller signs with accessKey.
func newShimFixture(t *testing.T, accessKey string) *shimFixture {
	t.Helper()
	admin := newFakeAdmin()
	server := httptest.NewServer(newShim(admin, rootUser))
	t.Cleanup(server.Close)
	be, err := backend.NewObjectStoreBackend(&store.ServiceConfig{
		AccessKey:   accessKey,
		SecretKey:   rootSecret,
		IAMEndpoint: server.URL,
		S3Endpoint:  server.URL,
		Region:      cositypes.DefaultRegion,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &shimFixture{admin: admin, backend: be, url: server.URL}
}

// withUser creates testUser through the shim.
func (f *shimFixture) withUser(t *testing.T) *shimFixture {
	t.Helper()
	if err := f.backend.CreateUser(context.Background(), testUser); err != nil {
		t.Fatal(err)
	}
	return f
}

// apiCode returns the IAM error code of err, or "" when it carries none.
func apiCode(err error) string {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode()
	}
	return ""
}

func TestAccessLifecycle(t *testing.T) {
	ctx := context.Background()
	f := newShimFixture(t, rootUser)
	policyName := inlinePolicyName(testUser, cositypes.AccessPolicyName)

	// Grant, in the driver's order.
	if err := f.backend.CreateUser(ctx, testUser); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if err := f.backend.PutUserPolicy(ctx, testUser, cositypes.AccessPolicyName, readDocument); err != nil {
		t.Fatalf("PutUserPolicy: %v", err)
	}
	credential, err := f.backend.CreateAccessKey(ctx, testUser)
	if err != nil {
		t.Fatalf("CreateAccessKey: %v", err)
	}

	user, ok := f.admin.user(testUser)
	if !ok {
		t.Fatal("MinIO has no user after CreateUser")
	}
	if !slices.Equal(user.policies, []string{policyName}) {
		t.Fatalf("attached policies = %v, want [%s]", user.policies, policyName)
	}
	if document, _ := f.admin.policy(policyName); document != readDocument {
		t.Fatalf("stored policy = %s, want %s", document, readDocument)
	}
	if keys := f.admin.accessKeys(testUser); !slices.Equal(keys, []string{credential.AccessKeyID}) {
		t.Fatalf("MinIO service accounts = %v, want [%s]", keys, credential.AccessKeyID)
	}
	if credential.SecretKey != "secret-"+credential.AccessKeyID {
		t.Fatalf("CreateAccessKey returned secret %q, not the service account's", credential.SecretKey)
	}
	listed, err := f.backend.ListAccessKeys(ctx, testUser)
	if err != nil {
		t.Fatalf("ListAccessKeys: %v", err)
	}
	if !slices.Equal(listed, []string{credential.AccessKeyID}) {
		t.Fatalf("ListAccessKeys = %v, want [%s]", listed, credential.AccessKeyID)
	}

	// Revoke, in the driver's order.
	if err := f.backend.DeleteAccessKey(ctx, testUser, credential.AccessKeyID); err != nil {
		t.Fatalf("DeleteAccessKey: %v", err)
	}
	if err := f.backend.DeleteUserPolicy(ctx, testUser, cositypes.AccessPolicyName); err != nil {
		t.Fatalf("DeleteUserPolicy: %v", err)
	}
	if err := f.backend.DeleteUser(ctx, testUser); err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}

	if _, ok := f.admin.user(testUser); ok {
		t.Fatal("MinIO still has the user after DeleteUser")
	}
	if _, ok := f.admin.policy(policyName); ok {
		t.Fatal("MinIO still has the inline policy after DeleteUserPolicy")
	}
	if keys := f.admin.accessKeys(testUser); len(keys) != 0 {
		t.Fatalf("MinIO still has service accounts %v after DeleteAccessKey", keys)
	}
}

func TestListAccessKeysOfUserWithoutKeysIsEmpty(t *testing.T) {
	f := newShimFixture(t, rootUser).withUser(t)

	keys, err := f.backend.ListAccessKeys(context.Background(), testUser)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 0 {
		t.Fatalf("ListAccessKeys = %v, want none", keys)
	}
}

func TestCreateUserKeepsExistingUser(t *testing.T) {
	f := newShimFixture(t, rootUser).withUser(t)
	before, _ := f.admin.user(testUser)

	err := f.backend.CreateUser(context.Background(), testUser)

	if !errors.Is(err, backend.ErrAlreadyExists) {
		t.Fatalf("second CreateUser error = %v, want ErrAlreadyExists", err)
	}
	if after, _ := f.admin.user(testUser); after.secret != before.secret {
		t.Fatal("second CreateUser replaced the MinIO user's secret")
	}
}

func TestConcurrentCreateUserCreatesOnce(t *testing.T) {
	f := newShimFixture(t, rootUser)
	const callers = 2
	// Hold each existence check's answer until every caller has one, so unserialized
	// callers all act on "no such user". A serialized shim waits out the timeout instead.
	var arrived atomic.Int32
	f.admin.afterGetUserInfo = func() {
		arrived.Add(1)
		deadline := time.Now().Add(200 * time.Millisecond)
		for arrived.Load() < callers && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
	}

	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Go(func() { errs[i] = f.backend.CreateUser(context.Background(), testUser) })
	}
	wg.Wait()

	created := 0
	for _, err := range errs {
		switch {
		case err == nil:
			created++
		case !errors.Is(err, backend.ErrAlreadyExists):
			t.Fatalf("CreateUser error = %v, want nil or ErrAlreadyExists", err)
		}
	}
	if created != 1 {
		t.Fatalf("%d of %d concurrent CreateUser calls succeeded, want 1", created, callers)
	}
}

func TestActionsOnMissingUserReportNotFound(t *testing.T) {
	ctx := context.Background()
	for name, call := range map[string]func(be backend.ObjectStoreBackend) error{
		"DeleteUser": func(be backend.ObjectStoreBackend) error { return be.DeleteUser(ctx, testUser) },
		"PutUserPolicy": func(be backend.ObjectStoreBackend) error {
			return be.PutUserPolicy(ctx, testUser, cositypes.AccessPolicyName, readDocument)
		},
		"DeleteUserPolicy": func(be backend.ObjectStoreBackend) error {
			return be.DeleteUserPolicy(ctx, testUser, cositypes.AccessPolicyName)
		},
		"ListAccessKeys": func(be backend.ObjectStoreBackend) error {
			_, err := be.ListAccessKeys(ctx, testUser)
			return err
		},
		"CreateAccessKey": func(be backend.ObjectStoreBackend) error {
			_, err := be.CreateAccessKey(ctx, testUser)
			return err
		},
		"DeleteAccessKey": func(be backend.ObjectStoreBackend) error {
			return be.DeleteAccessKey(ctx, testUser, "SVCACCT0000000000001")
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newShimFixture(t, rootUser)

			err := call(f.backend)

			if !errors.Is(err, backend.ErrNotFound) {
				t.Fatalf("error = %v, want ErrNotFound", err)
			}
		})
	}
}

func TestPutUserPolicyReplacesDocument(t *testing.T) {
	ctx := context.Background()
	f := newShimFixture(t, rootUser).withUser(t)
	policyName := inlinePolicyName(testUser, cositypes.AccessPolicyName)

	for _, document := range []string{readDocument, writeDocument} {
		if err := f.backend.PutUserPolicy(ctx, testUser, cositypes.AccessPolicyName, document); err != nil {
			t.Fatal(err)
		}
	}

	if document, _ := f.admin.policy(policyName); document != writeDocument {
		t.Fatalf("stored policy = %s, want the second document %s", document, writeDocument)
	}
	if user, _ := f.admin.user(testUser); !slices.Equal(user.policies, []string{policyName}) {
		t.Fatalf("attached policies = %v, want [%s] once", user.policies, policyName)
	}
}

func TestPutUserPolicyRejectsMalformedDocument(t *testing.T) {
	for name, document := range map[string]string{
		"document without a version": `{"Statement":[]}`,
		"statement with an invalid effect": `{"Version":"2012-10-17","Statement":[{"Effect":"Maybe",` +
			`"Action":["s3:GetObject"],"Resource":"arn:aws:s3:::bc-a/*"}]}`,
		"document that is not JSON": `{"Version":`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newShimFixture(t, rootUser).withUser(t)

			err := f.backend.PutUserPolicy(context.Background(), testUser, cositypes.AccessPolicyName, document)

			if code := apiCode(err); code != "MalformedPolicyDocument" {
				t.Fatalf("error code = %q (%v), want MalformedPolicyDocument", code, err)
			}
			if user, _ := f.admin.user(testUser); len(user.policies) != 0 {
				t.Fatalf("a rejected document left policies %v attached", user.policies)
			}
		})
	}
}

func TestDeleteUserPolicyReportsMissingPolicy(t *testing.T) {
	f := newShimFixture(t, rootUser).withUser(t)

	err := f.backend.DeleteUserPolicy(context.Background(), testUser, cositypes.AccessPolicyName)

	if !errors.Is(err, backend.ErrNotFound) {
		t.Fatalf("error = %v, want ErrNotFound", err)
	}
}

func TestCreateAccessKeyEnforcesQuota(t *testing.T) {
	ctx := context.Background()
	f := newShimFixture(t, rootUser).withUser(t)
	for range maxAccessKeys {
		if _, err := f.backend.CreateAccessKey(ctx, testUser); err != nil {
			t.Fatal(err)
		}
	}

	_, err := f.backend.CreateAccessKey(ctx, testUser)

	if !errors.Is(err, backend.ErrLimitExceeded) {
		t.Fatalf("error = %v, want ErrLimitExceeded", err)
	}
	if keys := f.admin.accessKeys(testUser); len(keys) != maxAccessKeys {
		t.Fatalf("MinIO has %d service accounts, want %d", len(keys), maxAccessKeys)
	}
}

func TestDeleteUserRefusesWhileAttachmentsRemain(t *testing.T) {
	ctx := context.Background()
	for name, attach := range map[string]func(be backend.ObjectStoreBackend) error{
		"access key left": func(be backend.ObjectStoreBackend) error {
			_, err := be.CreateAccessKey(ctx, testUser)
			return err
		},
		"inline policy left": func(be backend.ObjectStoreBackend) error {
			return be.PutUserPolicy(ctx, testUser, cositypes.AccessPolicyName, readDocument)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newShimFixture(t, rootUser).withUser(t)
			if err := attach(f.backend); err != nil {
				t.Fatal(err)
			}

			err := f.backend.DeleteUser(ctx, testUser)

			if code := apiCode(err); code != "DeleteConflict" {
				t.Fatalf("error code = %q (%v), want DeleteConflict", code, err)
			}
			if _, ok := f.admin.user(testUser); !ok {
				t.Fatal("DeleteUser removed the MinIO user despite the conflict")
			}
		})
	}
}

func TestDeleteAccessKeyReportsUnknownKey(t *testing.T) {
	f := newShimFixture(t, rootUser).withUser(t)

	err := f.backend.DeleteAccessKey(context.Background(), testUser, "SVCACCT9999999999999")

	if !errors.Is(err, backend.ErrNotFound) {
		t.Fatalf("error = %v, want ErrNotFound", err)
	}
}

func TestDeleteAccessKeyRejectsAnotherUsersKey(t *testing.T) {
	ctx := context.Background()
	f := newShimFixture(t, rootUser).withUser(t)
	if err := f.backend.CreateUser(ctx, otherUser); err != nil {
		t.Fatal(err)
	}
	other, err := f.backend.CreateAccessKey(ctx, otherUser)
	if err != nil {
		t.Fatal(err)
	}

	err = f.backend.DeleteAccessKey(ctx, testUser, other.AccessKeyID)

	if !errors.Is(err, backend.ErrNotFound) {
		t.Fatalf("error = %v, want ErrNotFound", err)
	}
	if keys := f.admin.accessKeys(otherUser); !slices.Equal(keys, []string{other.AccessKeyID}) {
		t.Fatalf("other user's service accounts = %v, want [%s]", keys, other.AccessKeyID)
	}
}

func TestRejectsCallerOtherThanRoot(t *testing.T) {
	f := newShimFixture(t, "not-the-root-user")

	err := f.backend.CreateUser(context.Background(), testUser)

	if !errors.Is(err, backend.ErrBadCredentials) {
		t.Fatalf("error = %v, want ErrBadCredentials", err)
	}
	if _, ok := f.admin.user(testUser); ok {
		t.Fatal("a rejected caller created a MinIO user")
	}
}

func TestRejectsUserNameWithCharacterMinIOReserves(t *testing.T) {
	for name, user := range map[string]string{
		"comma":       "ba-one,two",
		"equals sign": "ba-one=two",
	} {
		t.Run(name, func(t *testing.T) {
			f := newShimFixture(t, rootUser)

			err := f.backend.CreateUser(context.Background(), user)

			if code := apiCode(err); code != "ValidationError" {
				t.Fatalf("error code = %q (%v), want ValidationError", code, err)
			}
		})
	}
}

func TestRejectsUnsupportedAction(t *testing.T) {
	f := newShimFixture(t, rootUser)
	client := iam.NewFromConfig(aws.Config{
		Region:      cositypes.DefaultRegion,
		Credentials: credentials.NewStaticCredentialsProvider(rootUser, rootSecret, ""),
	}, func(o *iam.Options) { o.BaseEndpoint = aws.String(f.url) })

	_, err := client.GetUser(context.Background(), &iam.GetUserInput{UserName: aws.String(testUser)})

	if code := apiCode(err); code != "InvalidAction" {
		t.Fatalf("error code = %q (%v), want InvalidAction", code, err)
	}
}
