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
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/store"
)

// newS3Backend returns a backend whose S3 calls go to handler, and the URL of that
// S3 endpoint. Its IAM endpoint fails every request, so a test that reaches IAM by
// mistake fails loudly.
func newS3Backend(t *testing.T, region string, handler http.Handler) (*awsBackend, string) {
	t.Helper()
	s3Server := httptest.NewServer(handler)
	t.Cleanup(s3Server.Close)
	iamStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unexpected IAM request in an S3-only test", http.StatusInternalServerError)
	}))
	t.Cleanup(iamStub.Close)

	be, err := NewObjectStoreBackend(&store.ServiceConfig{
		AccessKey:   "access",
		SecretKey:   "secret",
		IAMEndpoint: iamStub.URL,
		S3Endpoint:  s3Server.URL,
		Region:      region,
	})
	if err != nil {
		t.Fatal(err)
	}
	return be.(*awsBackend), s3Server.URL
}

// writeS3Error answers the way an S3-compatible store does: an XML Error document
// that carries the S3 error code.
func writeS3Error(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>`+
		`<Error><Code>%s</Code><Message>%s</Message><RequestId>req-1</RequestId><HostId>host-1</HostId></Error>`,
		code, code)
}

// writeEmptyListing answers a ListObjectsV2 request for a bucket with no objects.
func writeEmptyListing(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/xml")
	_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>`+
		`<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`+
		`<Name>reports</Name><Prefix></Prefix><KeyCount>0</KeyCount><MaxKeys>1</MaxKeys>`+
		`<IsTruncated>false</IsTruncated></ListBucketResult>`)
}

// s3Request is what a fake S3 endpoint saw for one request.
type s3Request struct {
	method, path, rawQuery, authorization, body, objectLock string
}

// s3Requests records the requests an S3 handler receives. The server goroutine
// records while the test goroutine reads, so access is locked.
type s3Requests struct {
	mu   sync.Mutex
	list []s3Request
}

func (s *s3Requests) record(r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.list = append(s.list, s3Request{
		objectLock:    r.Header.Get("X-Amz-Bucket-Object-Lock-Enabled"),
		method:        r.Method,
		path:          r.URL.Path,
		rawQuery:      r.URL.RawQuery,
		authorization: r.Header.Get("Authorization"),
		body:          string(body),
	})
}

func (s *s3Requests) all() []s3Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]s3Request(nil), s.list...)
}

func TestCreateBucketOutcomes(t *testing.T) {
	tests := []struct {
		name      string
		putStatus int
		putCode   string // S3 error code for a non-2xx PUT; empty means success
		// headStatus answers the ownership probe, which CreateBucket sends only after a
		// generic BucketAlreadyExists answer.
		headStatus int
		wantErr    error
	}{
		{name: "new bucket", putStatus: http.StatusOK},
		{
			name:      "already owned by this account",
			putStatus: http.StatusConflict, putCode: "BucketAlreadyOwnedByYou",
		},
		{
			name:      "generic conflict, owned by this account",
			putStatus: http.StatusConflict, putCode: "BucketAlreadyExists",
			headStatus: http.StatusOK,
		},
		{
			name:      "generic conflict, owned by another account",
			putStatus: http.StatusConflict, putCode: "BucketAlreadyExists",
			headStatus: http.StatusForbidden, wantErr: ErrBucketTaken,
		},
		{
			name:      "generic conflict, probe finds no bucket",
			putStatus: http.StatusConflict, putCode: "BucketAlreadyExists",
			headStatus: http.StatusNotFound, wantErr: ErrBucketTaken,
		},
		{
			name:      "generic conflict, probe fails",
			putStatus: http.StatusConflict, putCode: "BucketAlreadyExists",
			headStatus: http.StatusBadRequest, wantErr: ErrBucketTaken,
		},
		{
			name:      "access denied",
			putStatus: http.StatusForbidden, putCode: "AccessDenied",
			wantErr: ErrAccessDenied,
		},
		{
			name:      "invalid bucket name",
			putStatus: http.StatusBadRequest, putCode: "InvalidBucketName",
			wantErr: ErrInvalidRequest,
		},
		{
			name:      "bucket quota reached",
			putStatus: http.StatusBadRequest, putCode: "TooManyBuckets",
			wantErr: ErrLimitExceeded,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var probes atomic.Int32
			be, _ := newS3Backend(t, "us-east-1", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodPut:
					if tc.putCode == "" {
						w.WriteHeader(tc.putStatus)
						return
					}
					writeS3Error(w, tc.putStatus, tc.putCode)
				case http.MethodHead:
					probes.Add(1)
					status := tc.headStatus
					if status == 0 {
						status = http.StatusNotFound
					}
					w.WriteHeader(status)
				default:
					http.NotFound(w, r)
				}
			}))

			err := be.CreateBucket(context.Background(), "reports", BucketOptions{})
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("CreateBucket: %v", err)
				}
			} else if !errors.Is(err, tc.wantErr) {
				t.Fatalf("CreateBucket error = %v, want %v", err, tc.wantErr)
			}

			wantProbes := int32(0)
			if tc.putCode == "BucketAlreadyExists" {
				wantProbes = 1
			}
			if got := probes.Load(); got != wantProbes {
				t.Fatalf("ownership probes = %d, want %d", got, wantProbes)
			}
		})
	}
}

func TestCreateBucketSendsLocationConstraintOutsideUSEast1(t *testing.T) {
	tests := []struct {
		region         string
		wantConstraint bool
	}{
		{region: "us-east-1"},
		{region: "eu-west-1", wantConstraint: true},
	}

	for _, tc := range tests {
		t.Run(tc.region, func(t *testing.T) {
			var seen s3Requests
			be, _ := newS3Backend(t, tc.region, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seen.record(r)
				w.WriteHeader(http.StatusOK)
			}))

			if err := be.CreateBucket(context.Background(), "reports", BucketOptions{}); err != nil {
				t.Fatalf("CreateBucket: %v", err)
			}
			requests := seen.all()
			if len(requests) != 1 || requests[0].method != http.MethodPut || requests[0].path != "/reports" {
				t.Fatalf("requests = %+v, want one PUT /reports", requests)
			}
			body := requests[0].body
			if tc.wantConstraint {
				want := "<LocationConstraint>" + tc.region + "</LocationConstraint>"
				if !strings.Contains(body, want) {
					t.Fatalf("body = %q, want it to contain %q", body, want)
				}
			} else if strings.Contains(body, "LocationConstraint") {
				t.Fatalf("body = %q, want no location constraint in %s", body, tc.region)
			}
		})
	}
}

func TestDeleteBucketOutcomes(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		code    string // S3 error code; empty means no body
		wantErr error
	}{
		{name: "empty bucket removed", status: http.StatusNoContent},
		{name: "bucket still has objects", status: http.StatusConflict, code: "BucketNotEmpty", wantErr: ErrBucketNotEmpty},
		{name: "bucket already gone", status: http.StatusNotFound, code: "NoSuchBucket", wantErr: ErrNotFound},
		{name: "access denied", status: http.StatusForbidden, code: "AccessDenied", wantErr: ErrAccessDenied},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var seen s3Requests
			be, _ := newS3Backend(t, "us-east-1", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seen.record(r)
				if tc.code == "" {
					w.WriteHeader(tc.status)
					return
				}
				writeS3Error(w, tc.status, tc.code)
			}))

			err := be.DeleteBucket(context.Background(), "reports")
			if requests := seen.all(); len(requests) != 1 || requests[0].method != http.MethodDelete || requests[0].path != "/reports" {
				t.Fatalf("requests = %+v, want one DELETE /reports", requests)
			}
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("DeleteBucket: %v", err)
				}
			} else if !errors.Is(err, tc.wantErr) {
				t.Fatalf("DeleteBucket error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestBucketExistsOutcomes(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		want    bool
		wantErr error
		// anyErr means the call must fail with some error that is not a sentinel.
		anyErr bool
	}{
		{name: "bucket present", status: http.StatusOK, want: true},
		{name: "bucket absent", status: http.StatusNotFound},
		{name: "bucket owned elsewhere or forbidden", status: http.StatusForbidden, wantErr: ErrAccessDenied},
		{name: "unexpected failure", status: http.StatusBadRequest, anyErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			be, _ := newS3Backend(t, "us-east-1", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodHead || r.URL.Path != "/reports" {
					http.NotFound(w, r)
					return
				}
				w.WriteHeader(tc.status)
			}))

			exists, err := be.BucketExists(context.Background(), "reports")
			if exists != tc.want {
				t.Fatalf("BucketExists = %v, want %v", exists, tc.want)
			}
			switch {
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("BucketExists error = %v, want %v", err, tc.wantErr)
				}
			case tc.anyErr:
				if err == nil || errors.Is(err, ErrNotFound) {
					t.Fatalf("BucketExists error = %v, want an unclassified failure", err)
				}
			default:
				if err != nil {
					t.Fatalf("BucketExists: %v", err)
				}
			}
		})
	}
}

// TestProbeListsOneObjectWithTheCredentialUnderTest checks the request a probe sends:
// it must list one object of the bucket and be signed with the key being tested, not
// with the backend's own key.
func TestProbeListsOneObjectWithTheCredentialUnderTest(t *testing.T) {
	var seen s3Requests
	be, _ := newS3Backend(t, "us-east-1", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.record(r)
		writeEmptyListing(w)
	}))
	credential := store.Credential{AccessKeyID: "PROBEKEY000000000001", SecretKey: "probe-secret"}

	if err := be.Probe(context.Background(), credential, "reports"); err != nil {
		t.Fatalf("Probe: %v", err)
	}
	requests := seen.all()
	if len(requests) != 1 {
		t.Fatalf("Probe sent %d requests, want 1", len(requests))
	}
	request := requests[0]
	if request.method != http.MethodGet || request.path != "/reports" {
		t.Fatalf("Probe sent %s %s, want GET /reports", request.method, request.path)
	}
	query, err := url.ParseQuery(request.rawQuery)
	if err != nil {
		t.Fatal(err)
	}
	if query.Get("list-type") != "2" || query.Get("max-keys") != "1" {
		t.Fatalf("query = %q, want list-type=2 and max-keys=1", request.rawQuery)
	}
	if !strings.Contains(request.authorization, "Credential=PROBEKEY000000000001/") {
		t.Fatalf("Authorization = %q, want the probed key", request.authorization)
	}
}

func TestProbeOutcomes(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		code    string
		wantErr error
	}{
		{name: "key can list", status: http.StatusOK},
		{name: "key may not list", status: http.StatusForbidden, code: "AccessDenied", wantErr: ErrAccessDenied},
		{name: "key unknown to the store", status: http.StatusForbidden, code: "InvalidAccessKeyId", wantErr: ErrBadCredentials},
		{name: "signature rejected", status: http.StatusForbidden, code: "SignatureDoesNotMatch", wantErr: ErrBadCredentials},
		{name: "bucket missing", status: http.StatusNotFound, code: "NoSuchBucket", wantErr: ErrNotFound},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			be, _ := newS3Backend(t, "us-east-1", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.code == "" {
					writeEmptyListing(w)
					return
				}
				writeS3Error(w, tc.status, tc.code)
			}))
			credential := store.Credential{AccessKeyID: "PROBEKEY000000000001", SecretKey: "probe-secret"}

			err := be.Probe(context.Background(), credential, "reports")
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("Probe: %v", err)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Probe error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestBackendReportsItsS3EndpointAndRegion(t *testing.T) {
	be, endpoint := newS3Backend(t, "eu-west-1", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	if got := be.S3Endpoint(); got != endpoint {
		t.Fatalf("S3Endpoint() = %q, want %q", got, endpoint)
	}
	if got := be.Region(); got != "eu-west-1" {
		t.Fatalf("Region() = %q, want eu-west-1", got)
	}
}
