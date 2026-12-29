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
	"strings"
	"testing"
)

func TestCreateBucketOptions(t *testing.T) {
	for _, tc := range []struct {
		name           string
		opts           BucketOptions
		wantLock       string
		wantVersioning bool
	}{
		{name: "none"},
		{name: "versioning", opts: BucketOptions{Versioning: true}, wantVersioning: true},
		{name: "object lock and versioning", opts: BucketOptions{ObjectLock: true, Versioning: true},
			wantLock: "true", wantVersioning: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var seen s3Requests
			be, _ := newS3Backend(t, "us-east-1", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seen.record(r)
				w.WriteHeader(http.StatusOK)
			}))
			if err := be.CreateBucket(context.Background(), "reports", tc.opts); err != nil {
				t.Fatalf("CreateBucket: %v", err)
			}
			requests := seen.all()
			if requests[0].method != http.MethodPut || requests[0].path != "/reports" ||
				requests[0].objectLock != tc.wantLock {
				t.Fatalf("create request = %+v, want PUT /reports with object lock %q", requests[0], tc.wantLock)
			}
			if !tc.wantVersioning {
				if len(requests) != 1 {
					t.Fatalf("requests = %+v, want only the create", requests)
				}
				return
			}
			if len(requests) != 2 || requests[1].method != http.MethodPut || requests[1].rawQuery != "versioning=" ||
				!strings.Contains(requests[1].body, "<Status>Enabled</Status>") {
				t.Fatalf("requests = %+v, want create then PUT ?versioning with Status Enabled", requests)
			}
		})
	}
}

func TestCreateBucketAppliesVersioningToExistingBucket(t *testing.T) {
	var seen s3Requests
	be, _ := newS3Backend(t, "us-east-1", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.record(r)
		if r.URL.RawQuery == "" {
			writeS3Error(w, http.StatusConflict, "BucketAlreadyOwnedByYou")
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	if err := be.CreateBucket(context.Background(), "reports", BucketOptions{Versioning: true}); err != nil {
		t.Fatalf("CreateBucket: %v", err)
	}
	if got := len(seen.all()); got != 2 {
		t.Fatalf("requests = %d, want create and versioning", got)
	}
}

func TestCreateBucketVersioningFailureIsClassified(t *testing.T) {
	be, _ := newS3Backend(t, "us-east-1", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery == "versioning=" {
			writeS3Error(w, http.StatusForbidden, "AccessDenied")
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	err := be.CreateBucket(context.Background(), "reports", BucketOptions{Versioning: true})
	if !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("error = %v, want ErrAccessDenied", err)
	}
}
