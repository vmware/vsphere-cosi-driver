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
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/store"
	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
)

type rotatingResolver struct {
	cfg *store.ServiceConfig
}

func (r *rotatingResolver) Resolve(context.Context, map[string]string) (*store.ServiceConfig, error) {
	return r.cfg, nil
}

func TestProviderCachesBackendAndRefreshesOnConfigurationChange(t *testing.T) {
	resolver := &rotatingResolver{cfg: &store.ServiceConfig{
		AccessKey:   "access-v1",
		SecretKey:   "secret-v1",
		IAMEndpoint: "http://iam.example",
		S3Endpoint:  "http://s3.example",
		Region:      "us-east-1",
	}}
	provider := NewProvider(resolver)
	parameters := map[string]string{cositypes.ParameterObjectStore: "rapid/os"}

	first, err := provider.ForObjectStore(context.Background(), parameters)
	if err != nil {
		t.Fatal(err)
	}
	second, err := provider.ForObjectStore(context.Background(), parameters)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatal("provider rebuilt an unchanged ObjectStore backend")
	}

	resolver.cfg = &store.ServiceConfig{
		AccessKey:   "access-v2",
		SecretKey:   "secret-v2",
		IAMEndpoint: "http://iam.example",
		S3Endpoint:  "http://s3.example",
		Region:      "us-east-1",
	}
	rotated, err := provider.ForObjectStore(context.Background(), parameters)
	if err != nil {
		t.Fatal(err)
	}
	if rotated == first {
		t.Fatal("provider reused a backend after credential rotation")
	}
	again, err := provider.ForObjectStore(context.Background(), parameters)
	if err != nil {
		t.Fatal(err)
	}
	if again != rotated {
		t.Fatal("provider did not reuse the refreshed backend")
	}
}

func TestRedactedURLDoesNotIncludeQueryValues(t *testing.T) {
	value, err := url.Parse("https://s3.example/bucket?X-Amz-Credential=access-key&uploadId=secret-upload-id")
	if err != nil {
		t.Fatal(err)
	}
	got := redactedURL(value)
	want := "https://s3.example/bucket?X-Amz-Credential&uploadId"
	if got != want {
		t.Fatalf("redacted URL = %q, want %q", got, want)
	}
}

// TestProviderKeepsOneBackendPerStoreAndProject verifies that two projects on one
// store do not replace each other's cached backend.
func TestProviderKeepsOneBackendPerStoreAndProject(t *testing.T) {
	resolver := &rotatingResolver{cfg: &store.ServiceConfig{
		AccessKey: "access", SecretKey: "secret",
		IAMEndpoint: "http://iam.example", S3Endpoint: "http://s3.example", Region: "us-east-1",
	}}
	provider := NewProvider(resolver)
	forProject := func(project string) map[string]string {
		parameters := map[string]string{cositypes.ParameterObjectStore: "rapid/os"}
		if project != "" {
			parameters[cositypes.ParameterProject] = project
		}
		return parameters
	}
	get := func(project string) ObjectStoreBackend {
		t.Helper()
		backend, err := provider.ForObjectStore(context.Background(), forProject(project))
		if err != nil {
			t.Fatal(err)
		}
		return backend
	}

	a, b, none := get("proj-a"), get("proj-b"), get("")
	if a == b || a == none || b == none {
		t.Fatal("projects of one store share a cached backend")
	}
	if get("proj-a") != a || get("proj-b") != b || get("") != none {
		t.Fatal("a project's backend was rebuilt although its credential did not change")
	}
	if get(" proj-a ") != a {
		t.Fatal("a project with surrounding spaces is cached apart from the trimmed one")
	}

	spaced, err := provider.ForObjectStore(context.Background(), map[string]string{
		cositypes.ParameterObjectStore: " rapid/os ",
		cositypes.ParameterProject:     "proj-a",
	})
	if err != nil {
		t.Fatal(err)
	}
	if spaced != a {
		t.Fatal("an ObjectStore with surrounding spaces is cached apart from the trimmed one")
	}
}

func newTestBackend(t *testing.T, handler http.Handler) (*awsBackend, func()) {
	t.Helper()
	server := httptest.NewServer(handler)
	backend, err := NewObjectStoreBackend(&store.ServiceConfig{
		AccessKey:   "access",
		SecretKey:   "secret",
		IAMEndpoint: server.URL,
		S3Endpoint:  server.URL,
		Region:      "us-east-1",
	})
	if err != nil {
		server.Close()
		t.Fatal(err)
	}
	return backend.(*awsBackend), server.Close
}

func TestCreateBucketUsesRegionConstraint(t *testing.T) {
	var body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		body = string(data)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	be, err := NewObjectStoreBackend(&store.ServiceConfig{
		AccessKey:   "access",
		SecretKey:   "secret",
		IAMEndpoint: server.URL,
		S3Endpoint:  server.URL,
		Region:      "eu-west-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := be.CreateBucket(context.Background(), "reports"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "<LocationConstraint>eu-west-1</LocationConstraint>") {
		t.Fatalf("CreateBucket body does not contain the region constraint: %q", body)
	}
}

func TestCreateBucketAcceptsGenericAlreadyExistsWhenOwned(t *testing.T) {
	be, closeServer := newTestBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `<Error><Code>BucketAlreadyExists</Code></Error>`)
			return
		}
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	defer closeServer()

	if err := be.CreateBucket(context.Background(), "reports"); err != nil {
		t.Fatalf("same-owner generic conflict should be idempotent: %v", err)
	}
}

func TestBucketExistsAcceptsHTTPNotFoundWithoutErrorCode(t *testing.T) {
	be, closeServer := newTestBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer closeServer()

	exists, err := be.BucketExists(context.Background(), "reports")
	if err != nil {
		t.Fatalf("HTTP 404 should mean the bucket is absent: %v", err)
	}
	if exists {
		t.Fatal("BucketExists returned true for HTTP 404")
	}
}

func TestGetUserPolicyDecodesDocument(t *testing.T) {
	be, closeServer := newTestBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if got := r.FormValue("Action"); got != "GetUserPolicy" {
			http.Error(w, "unexpected action "+got, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/xml")
		_, _ = io.WriteString(w, `<GetUserPolicyResponse xmlns="https://iam.amazonaws.com/doc/2010-05-08/"><GetUserPolicyResult><PolicyDocument>%7B%22Statement%22%3A%5B%7B%22Resource%22%3A%22a%2Bb%22%7D%5D%7D</PolicyDocument></GetUserPolicyResult></GetUserPolicyResponse>`)
	}))
	defer closeServer()

	document, err := be.GetUserPolicy(context.Background(), "ba-user", "policy")
	if err != nil {
		t.Fatal(err)
	}
	if document != `{"Statement":[{"Resource":"a+b"}]}` {
		t.Fatalf("document = %q, want decoded JSON", document)
	}
}

func TestBareHTTP404IsNotSuccessForDeleteOperations(t *testing.T) {
	tests := []struct {
		name string
		call func(*awsBackend) error
	}{
		{
			name: "delete bucket",
			call: func(be *awsBackend) error {
				return be.DeleteBucket(context.Background(), "reports")
			},
		},
		{
			name: "delete user",
			call: func(be *awsBackend) error {
				return be.DeleteUser(context.Background(), "ba-user")
			},
		},
		{
			name: "delete user policy",
			call: func(be *awsBackend) error {
				return be.DeleteUserPolicy(context.Background(), "ba-user", "cosi")
			},
		},
		{
			name: "delete access key",
			call: func(be *awsBackend) error {
				return be.DeleteAccessKey(context.Background(), "ba-user", "access-key")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			be, closeServer := newTestBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.NotFound(w, r)
			}))
			defer closeServer()

			err := tc.call(be)
			if err == nil {
				t.Fatal("bare HTTP 404 was treated as a successful delete")
			}
			if errors.Is(err, ErrNotFound) {
				t.Fatalf("bare HTTP 404 was classified as an idempotent not-found result: %v", err)
			}
		})
	}
}

func TestClassifyIsOperationAware(t *testing.T) {
	responseError := func(statusCode int) error {
		return &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{
				Response: &http.Response{StatusCode: statusCode},
			},
			Err: errors.New("HTML error page"),
		}
	}
	sdkDerivedNotFound := &smithyhttp.ResponseError{
		Response: &smithyhttp.Response{
			Response: &http.Response{StatusCode: http.StatusNotFound},
		},
		Err: &smithy.GenericAPIError{Code: "NotFound", Message: "Not Found", Fault: smithy.FaultClient},
	}

	tests := []struct {
		name          string
		op            operation
		err           error
		wantSentinel  error
		wantStatus    codes.Code
		wantSameError bool
	}{
		{
			name:         "head bucket accepts code-less 404",
			op:           operationHeadBucket,
			err:          responseError(http.StatusNotFound),
			wantSentinel: ErrNotFound,
		},
		{
			name:          "delete bucket keeps code-less 404 retryable",
			op:            operationDeleteBucket,
			err:           responseError(http.StatusNotFound),
			wantSameError: true,
		},
		{
			name:          "IAM keeps code-less 404 retryable",
			op:            operationDeleteUser,
			err:           responseError(http.StatusNotFound),
			wantSameError: true,
		},
		{
			name:         "head bucket accepts SDK-derived code-less 404",
			op:           operationHeadBucket,
			err:          sdkDerivedNotFound,
			wantSentinel: ErrNotFound,
		},
		{
			name:          "delete bucket rejects SDK-derived code-less 404",
			op:            operationDeleteBucket,
			err:           sdkDerivedNotFound,
			wantSameError: true,
		},
		{
			name:         "S3 no such bucket uses API code",
			op:           operationDeleteBucket,
			err:          &s3types.NoSuchBucket{Message: aws.String("bucket does not exist")},
			wantSentinel: ErrNotFound,
		},
		{
			name:         "IAM no such entity uses API code",
			op:           operationDeleteUser,
			err:          &iamtypes.NoSuchEntityException{Message: aws.String("user does not exist")},
			wantSentinel: ErrNotFound,
		},
		{
			name:         "invalid bucket name maps to retryable sentinel",
			op:           operationCreateBucket,
			err:          &smithy.GenericAPIError{Code: "InvalidBucketName", Message: "invalid bucket name", Fault: smithy.FaultClient},
			wantSentinel: ErrInvalidRequest,
		},
		{
			name:         "invalid IAM input maps to retryable sentinel",
			op:           operationCreateUser,
			err:          &iamtypes.InvalidInputException{Message: aws.String("invalid user name")},
			wantSentinel: ErrInvalidRequest,
		},
		{
			name:         "malformed policy maps to retryable sentinel",
			op:           operationPutUserPolicy,
			err:          &iamtypes.MalformedPolicyDocumentException{Message: aws.String("malformed policy")},
			wantSentinel: ErrInvalidRequest,
		},
		{
			name:         "delete conflict is retryable",
			op:           operationDeleteUser,
			err:          &iamtypes.DeleteConflictException{Message: aws.String("user has attached keys")},
			wantSentinel: ErrConflict,
		},
		{
			name:       "clock skew remains retryable with a useful status",
			op:         operationCreateBucket,
			err:        &smithy.GenericAPIError{Code: "RequestTimeTooSkewed", Message: "request time too skewed", Fault: smithy.FaultClient},
			wantStatus: codes.Unavailable,
		},
		{
			name:         "bucket not empty is a sentinel",
			op:           operationDeleteBucket,
			err:          &smithy.GenericAPIError{Code: "BucketNotEmpty", Message: "bucket has objects", Fault: smithy.FaultClient},
			wantSentinel: ErrBucketNotEmpty,
		},
		{
			name:         "bucket name owned by another account",
			op:           operationCreateBucket,
			err:          &smithy.GenericAPIError{Code: "BucketAlreadyExists", Message: "name taken", Fault: smithy.FaultClient},
			wantSentinel: ErrBucketTaken,
		},
		{
			name:         "access denied by code",
			op:           operationPutUserPolicy,
			err:          &smithy.GenericAPIError{Code: "AccessDenied", Message: "denied", Fault: smithy.FaultClient},
			wantSentinel: ErrAccessDenied,
		},
		{
			name:         "forbidden without a code",
			op:           operationCreateBucket,
			err:          responseError(http.StatusForbidden),
			wantSentinel: ErrAccessDenied,
		},
		{
			name:         "unknown key or bad signature",
			op:           operationListAccessKeys,
			err:          &smithy.GenericAPIError{Code: "InvalidAccessKeyId", Message: "unknown key", Fault: smithy.FaultClient},
			wantSentinel: ErrBadCredentials,
		},
		{
			name:         "too many buckets is a limit",
			op:           operationCreateBucket,
			err:          &smithy.GenericAPIError{Code: "TooManyBuckets", Message: "limit reached", Fault: smithy.FaultClient},
			wantSentinel: ErrLimitExceeded,
		},
		{
			name:         "no such entity is not found",
			op:           operationDeleteAccessKey,
			err:          &smithy.GenericAPIError{Code: "NoSuchEntity", Message: "no such key", Fault: smithy.FaultClient},
			wantSentinel: ErrNotFound,
		},
		{
			name: "unlisted 404 code is not found",
			op:   operationDeleteBucket,
			err: &smithyhttp.ResponseError{
				Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusNotFound}},
				Err:      &smithy.GenericAPIError{Code: "NoSuchUpload", Message: "upload gone", Fault: smithy.FaultClient},
			},
			wantSentinel: ErrNotFound,
		},
		{
			name:          "unrecognized client error comes back unchanged",
			op:            operationCreateBucket,
			err:           responseError(http.StatusBadRequest),
			wantSameError: true,
		},
		{
			name:          "transport failure comes back unchanged",
			op:            operationHeadBucket,
			err:           errors.New("connection reset by peer"),
			wantSameError: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := classify(tc.op, tc.err)
			if got == nil {
				t.Fatal("classify returned nil")
			}
			if tc.wantSentinel != nil && !errors.Is(got, tc.wantSentinel) {
				t.Fatalf("classify(%s) = %v, want %v", tc.op, got, tc.wantSentinel)
			}
			if tc.wantStatus != codes.OK && status.Code(got) != tc.wantStatus {
				t.Fatalf("classify(%s) status = %v, want %v: %v", tc.op, status.Code(got), tc.wantStatus, got)
			}
			if tc.wantSameError && got != tc.err {
				t.Fatalf("classify(%s) returned %T, want original %T: %v", tc.op, got, tc.err, got)
			}
		})
	}
}
