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
	"testing"

	"go.uber.org/zap/zapcore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	cosi "sigs.k8s.io/container-object-storage-interface/proto"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/backend"
)

func TestBucketOptions(t *testing.T) {
	for _, tc := range []struct {
		name        string
		params      map[string]string
		want        backend.BucketOptions
		wantImplied bool
		wantInvalid bool
	}{
		{name: "none", params: map[string]string{}},
		{name: "versioning", params: map[string]string{"versioning": "true"},
			want: backend.BucketOptions{Versioning: true}},
		{name: "versioning false", params: map[string]string{"versioning": "false"}},
		{name: "lock with versioning", params: map[string]string{"objectLock": "true", "versioning": "true"},
			want: backend.BucketOptions{ObjectLock: true, Versioning: true}},
		{name: "lock implies versioning", params: map[string]string{"objectLock": "true"},
			want: backend.BucketOptions{ObjectLock: true, Versioning: true}, wantImplied: true},
		{name: "lock false", params: map[string]string{"objectLock": "false"}},
		{name: "lock with versioning false", params: map[string]string{"objectLock": "true", "versioning": "false"},
			wantInvalid: true},
		{name: "versioning not a boolean", params: map[string]string{"versioning": "yes"}, wantInvalid: true},
		{name: "lock not a boolean", params: map[string]string{"objectLock": "True"}, wantInvalid: true},
		{name: "empty value", params: map[string]string{"versioning": ""}, wantInvalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, implied, err := bucketOptions(tc.params)
			if tc.wantInvalid {
				if status.Code(err) != codes.InvalidArgument {
					t.Fatalf("code = %v, want InvalidArgument", status.Code(err))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want || implied != tc.wantImplied {
				t.Fatalf("got %+v implied=%v, want %+v implied=%v", got, implied, tc.want, tc.wantImplied)
			}
		})
	}
}

func TestBucketClassAcceptsFeatureParametersAndAccessClassDoesNot(t *testing.T) {
	params := map[string]string{"objectStore": "team-a/store-a", "versioning": "true", "objectLock": "true"}
	if err := validateBucketClassParameters(params); err != nil {
		t.Fatalf("bucket class: %v", err)
	}
	if status.Code(validateAccessClassParameters(params)) != codes.InvalidArgument {
		t.Fatal("access class accepted bucket class parameters")
	}
}

func TestDriverCreateBucketPassesOptions(t *testing.T) {
	ff := newFaultFixture()
	delete(ff.be.buckets, testBucket)
	logs := ff.logTo(zapcore.InfoLevel)
	params := testBucketParameters()
	params["objectLock"] = "true"

	_, err := ff.srv.DriverCreateBucket(context.Background(), &cosi.DriverCreateBucketRequest{
		BucketId:   testBucket,
		Protocols:  []*cosi.ObjectProtocol{{Type: cosi.ObjectProtocol_S3}},
		Parameters: params,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := ff.be.bucketOptions[testBucket]; got != (backend.BucketOptions{ObjectLock: true, Versioning: true}) {
		t.Fatalf("options = %+v, want object lock and implied versioning", got)
	}
	if n := logs.FilterMessage("versioning enabled because object lock requires it").Len(); n != 1 {
		t.Fatalf("implied-versioning log lines = %d, want 1", n)
	}
}

func TestDriverCreateBucketRejectsConflictingOptions(t *testing.T) {
	f := newFixture()
	delete(f.be.buckets, testBucket)
	params := testBucketParameters()
	params["objectLock"] = "true"
	params["versioning"] = "false"

	_, err := f.srv.DriverCreateBucket(context.Background(), &cosi.DriverCreateBucketRequest{
		BucketId:   testBucket,
		Protocols:  []*cosi.ObjectProtocol{{Type: cosi.ObjectProtocol_S3}},
		Parameters: params,
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("code = %v, want InvalidArgument", status.Code(err))
	}
	if f.be.buckets[testBucket] {
		t.Fatal("bucket was created")
	}
}
