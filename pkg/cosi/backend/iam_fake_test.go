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

package backend

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/store"
	iamfake "sigs.k8s.io/vsphere-cosi-driver/test/fakes/iam"
)

const (
	iamFakeAdminKey    = "SVCCOSIKEYFORTESTS001"
	iamFakeAdminSecret = "svc-cosi-secret-for-tests"
	iamFakePolicy      = "cosi-access"
	iamFakeDocument    = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow",` +
		`"Action":["s3:GetObject"],"Resource":"arn:aws:s3:::bucket/*"}]}`
)

// newBackendForIAMFake returns a backend whose IAM calls go to srv. Its S3 endpoint
// fails every request, so a test that reaches S3 by mistake fails loudly.
func newBackendForIAMFake(t *testing.T, srv *iamfake.Server, accessKey, secretKey string) *awsBackend {
	t.Helper()
	s3Stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unexpected S3 request in an IAM-only test", http.StatusInternalServerError)
	}))
	t.Cleanup(s3Stub.Close)

	be, err := NewObjectStoreBackend(&store.ServiceConfig{
		AccessKey:   accessKey,
		SecretKey:   secretKey,
		IAMEndpoint: srv.URL(),
		S3Endpoint:  s3Stub.URL,
		Region:      "us-east-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	return be.(*awsBackend)
}

func newIAMFakeServer(t *testing.T, opts ...iamfake.Option) *iamfake.Server {
	t.Helper()
	opts = append([]iamfake.Option{iamfake.WithAdminCredentials(iamFakeAdminKey, iamFakeAdminSecret)}, opts...)
	return iamfake.New(t, opts...)
}

// TestIAMLifecycleThroughBackend drives every IAM operation the backend exposes against
// the fake and checks the state IAM ends in.
func TestIAMLifecycleThroughBackend(t *testing.T) {
	ctx := context.Background()
	srv := newIAMFakeServer(t)
	be := newBackendForIAMFake(t, srv, iamFakeAdminKey, iamFakeAdminSecret)

	if err := be.CreateUser(ctx, "ba-alice"); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if err := be.PutUserPolicy(ctx, "ba-alice", iamFakePolicy, iamFakeDocument); err != nil {
		t.Fatalf("PutUserPolicy: %v", err)
	}
	got, err := be.GetUserPolicy(ctx, "ba-alice", iamFakePolicy)
	if err != nil {
		t.Fatalf("GetUserPolicy: %v", err)
	}
	if got != iamFakeDocument {
		t.Fatalf("GetUserPolicy = %q, want the stored document", got)
	}

	ids, err := be.ListAccessKeys(ctx, "ba-alice")
	if err != nil || len(ids) != 0 {
		t.Fatalf("ListAccessKeys before any key = %v, %v", ids, err)
	}
	credential, err := be.CreateAccessKey(ctx, "ba-alice")
	if err != nil {
		t.Fatalf("CreateAccessKey: %v", err)
	}
	if !strings.HasPrefix(credential.AccessKeyID, "AKIA") || credential.SecretKey == "" {
		t.Fatalf("credential = %+v", credential)
	}
	ids, err = be.ListAccessKeys(ctx, "ba-alice")
	if err != nil || len(ids) != 1 || ids[0] != credential.AccessKeyID {
		t.Fatalf("ListAccessKeys after create = %v, %v", ids, err)
	}

	if err := be.DeleteAccessKey(ctx, "ba-alice", credential.AccessKeyID); err != nil {
		t.Fatalf("DeleteAccessKey: %v", err)
	}
	if err := be.DeleteUserPolicy(ctx, "ba-alice", iamFakePolicy); err != nil {
		t.Fatalf("DeleteUserPolicy: %v", err)
	}
	if err := be.DeleteUser(ctx, "ba-alice"); err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}
	if users := srv.Users(); len(users) != 0 {
		t.Fatalf("users left behind: %v", users)
	}
}

// TestIAMErrorsAreClassifiedForTheDriver checks that each IAM error the fake returns
// reaches the driver as the sentinel its service layer branches on.
func TestIAMErrorsAreClassifiedForTheDriver(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name string
		run  func(t *testing.T, be *awsBackend) error
		want error
	}{
		{
			name: "second CreateUser is already exists",
			run: func(t *testing.T, be *awsBackend) error {
				if err := be.CreateUser(ctx, "ba-alice"); err != nil {
					t.Fatal(err)
				}
				return be.CreateUser(ctx, "ba-alice")
			},
			want: ErrAlreadyExists,
		},
		{
			name: "GetUserPolicy on a missing policy is not found",
			run: func(t *testing.T, be *awsBackend) error {
				if err := be.CreateUser(ctx, "ba-alice"); err != nil {
					t.Fatal(err)
				}
				_, err := be.GetUserPolicy(ctx, "ba-alice", iamFakePolicy)
				return err
			},
			want: ErrNotFound,
		},
		{
			name: "GetUserPolicy for a missing user is not found",
			run: func(t *testing.T, be *awsBackend) error {
				_, err := be.GetUserPolicy(ctx, "ba-ghost", iamFakePolicy)
				return err
			},
			want: ErrNotFound,
		},
		{
			name: "DeleteUser while a key remains is a conflict",
			run: func(t *testing.T, be *awsBackend) error {
				if err := be.CreateUser(ctx, "ba-alice"); err != nil {
					t.Fatal(err)
				}
				if _, err := be.CreateAccessKey(ctx, "ba-alice"); err != nil {
					t.Fatal(err)
				}
				return be.DeleteUser(ctx, "ba-alice")
			},
			want: ErrConflict,
		},
		{
			name: "DeleteAccessKey on an unknown key is not found",
			run: func(t *testing.T, be *awsBackend) error {
				if err := be.CreateUser(ctx, "ba-alice"); err != nil {
					t.Fatal(err)
				}
				return be.DeleteAccessKey(ctx, "ba-alice", "TESTKEYNOTFOUND000000")
			},
			want: ErrNotFound,
		},
		{
			name: "a third access key is over the quota",
			run: func(t *testing.T, be *awsBackend) error {
				if err := be.CreateUser(ctx, "ba-alice"); err != nil {
					t.Fatal(err)
				}
				for i := 0; i < 2; i++ {
					if _, err := be.CreateAccessKey(ctx, "ba-alice"); err != nil {
						t.Fatal(err)
					}
				}
				_, err := be.CreateAccessKey(ctx, "ba-alice")
				return err
			},
			want: ErrLimitExceeded,
		},
		{
			name: "a malformed policy document is an invalid request",
			run: func(t *testing.T, be *awsBackend) error {
				if err := be.CreateUser(ctx, "ba-alice"); err != nil {
					t.Fatal(err)
				}
				return be.PutUserPolicy(ctx, "ba-alice", iamFakePolicy, "not json")
			},
			want: ErrInvalidRequest,
		},
		{
			name: "a policy over the inline quota is a limit error",
			run: func(t *testing.T, be *awsBackend) error {
				if err := be.CreateUser(ctx, "ba-alice"); err != nil {
					t.Fatal(err)
				}
				oversized := `{"Statement":["` + strings.Repeat("x", 2100) + `"]}`
				return be.PutUserPolicy(ctx, "ba-alice", iamFakePolicy, oversized)
			},
			want: ErrLimitExceeded,
		},
		{
			name: "ListAccessKeys for a missing user is not found",
			run: func(t *testing.T, be *awsBackend) error {
				_, err := be.ListAccessKeys(ctx, "ba-ghost")
				return err
			},
			want: ErrNotFound,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newIAMFakeServer(t)
			be := newBackendForIAMFake(t, srv, iamFakeAdminKey, iamFakeAdminSecret)
			err := tc.run(t, be)
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestWrongSecretIsBadCredentials(t *testing.T) {
	srv := newIAMFakeServer(t)
	be := newBackendForIAMFake(t, srv, iamFakeAdminKey, "not-the-secret")

	_, err := be.ListAccessKeys(context.Background(), "ba-alice")
	if !errors.Is(err, ErrBadCredentials) {
		t.Fatalf("error = %v, want ErrBadCredentials", err)
	}
}

func TestTransientIAMFailureIsRetried(t *testing.T) {
	ctx := context.Background()
	srv := newIAMFakeServer(t)
	be := newBackendForIAMFake(t, srv, iamFakeAdminKey, iamFakeAdminSecret)
	srv.InjectFault(iamfake.Fault{Action: "CreateUser", Code: "ServiceUnavailable", Times: 1})

	if err := be.CreateUser(ctx, "ba-alice"); err != nil {
		t.Fatalf("CreateUser should succeed after one transient failure: %v", err)
	}
	if !srv.HasUser("ba-alice") {
		t.Fatal("user was not created on the retry")
	}
}

// TestClockSkewIsUnavailable checks the one IAM error that becomes a gRPC status rather
// than a sentinel: the request time is outside IAM's window, so the object store is
// considered temporarily unusable.
func TestClockSkewIsUnavailable(t *testing.T) {
	srv := iamfake.New(t,
		iamfake.WithAdminCredentials(iamFakeAdminKey, iamFakeAdminSecret),
		iamfake.WithClock(func() time.Time { return time.Now().Add(time.Hour) }))
	be := newBackendForIAMFake(t, srv, iamFakeAdminKey, iamFakeAdminSecret)

	err := be.CreateUser(context.Background(), "ba-alice")
	if got := status.Code(err); got != codes.Unavailable {
		t.Fatalf("status code = %v (%v), want Unavailable", got, err)
	}
}

// TestGetUserPolicyDecodesWhatIAMReturns checks the one place the backend has to undo
// an encoding: IAM returns the document URL-encoded, and the backend must hand back the
// original JSON. Special characters are included on purpose.
func TestGetUserPolicyDecodesWhatIAMReturns(t *testing.T) {
	ctx := context.Background()
	srv := newIAMFakeServer(t)
	be := newBackendForIAMFake(t, srv, iamFakeAdminKey, iamFakeAdminSecret)
	if err := be.CreateUser(ctx, "ba-alice"); err != nil {
		t.Fatal(err)
	}

	doc := `{"Statement":[{"Resource":"arn:aws:s3:::a+b c/*","Condition":{"StringEquals":{"k":"v%20x"}}}]}`
	if err := be.PutUserPolicy(ctx, "ba-alice", iamFakePolicy, doc); err != nil {
		t.Fatal(err)
	}
	got, err := be.GetUserPolicy(ctx, "ba-alice", iamFakePolicy)
	if err != nil {
		t.Fatal(err)
	}
	if got != doc {
		t.Fatalf("GetUserPolicy = %q, want %q", got, doc)
	}
}
