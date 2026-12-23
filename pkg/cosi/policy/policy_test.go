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

package policy

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	cosi "sigs.k8s.io/container-object-storage-interface/proto"
)

func decode(t *testing.T, raw string) document {
	t.Helper()
	var doc document
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("policy is not valid JSON: %v", err)
	}
	return doc
}

// allowed returns "action resource" for every allowed pair.
func allowed(doc document) map[string]bool {
	out := map[string]bool{}
	for _, st := range doc.Statement {
		for _, resource := range st.Resource {
			for _, action := range st.Action {
				out[action+" "+resource] = true
			}
		}
	}
	return out
}

func TestParseMode(t *testing.T) {
	cases := map[cosi.AccessMode_Mode]Mode{
		cosi.AccessMode_ANY:        None,
		cosi.AccessMode_READ_ONLY:  ReadOnly,
		cosi.AccessMode_WRITE_ONLY: WriteOnly,
		cosi.AccessMode_READ_WRITE: ReadWrite,
	}
	for in, want := range cases {
		got, err := ParseMode(in)
		if err != nil || got != want {
			t.Errorf("ParseMode(%v) = %v, %v; want %v", in, got, err, want)
		}
	}
	if _, err := ParseMode(cosi.AccessMode_UNKNOWN); err == nil {
		t.Error("ParseMode(UNKNOWN) must fail")
	}
}

func TestBuildDesignExample(t *testing.T) {
	// The reports-rw sample from the design: objectData ReadWrite, objectMetadata
	// ReadWrite, bucketMetadata ReadOnly.
	raw, err := Build([]BucketAccess{{
		Bucket: "bc-1", ObjectData: ReadWrite, ObjectMetadata: ReadWrite, BucketMetadata: ReadOnly,
	}})
	if err != nil {
		t.Fatal(err)
	}
	got := allowed(decode(t, raw))
	want := []string{
		"s3:AbortMultipartUpload arn:aws:s3:::bc-1/*",
		"s3:DeleteObject arn:aws:s3:::bc-1/*",
		"s3:GetObject arn:aws:s3:::bc-1/*",
		"s3:ListMultipartUploadParts arn:aws:s3:::bc-1/*",
		"s3:PutObject arn:aws:s3:::bc-1/*",
		"s3:ListBucket arn:aws:s3:::bc-1",
		"s3:GetObjectTagging arn:aws:s3:::bc-1/*",
		"s3:PutObjectTagging arn:aws:s3:::bc-1/*",
		"s3:DeleteObjectTagging arn:aws:s3:::bc-1/*",
		"s3:GetBucketTagging arn:aws:s3:::bc-1",
	}
	if len(got) != len(want) {
		t.Errorf("got %d permissions, want %d: %v", len(got), len(want), got)
	}
	for _, w := range want {
		if !got[w] {
			t.Errorf("missing permission %q", w)
		}
	}
}

func TestBuildWriteOnlyCannotList(t *testing.T) {
	raw, err := Build([]BucketAccess{{Bucket: "bc-1", ObjectData: WriteOnly}})
	if err != nil {
		t.Fatal(err)
	}
	got := allowed(decode(t, raw))
	if got["s3:ListBucket arn:aws:s3:::bc-1"] || got["s3:GetObject arn:aws:s3:::bc-1/*"] {
		t.Errorf("write-only access must not read or list: %v", got)
	}
	for _, permission := range []string{
		"s3:AbortMultipartUpload arn:aws:s3:::bc-1/*",
		"s3:ListMultipartUploadParts arn:aws:s3:::bc-1/*",
		"s3:PutObject arn:aws:s3:::bc-1/*",
	} {
		if !got[permission] {
			t.Errorf("write-only access must allow %q: %v", permission, got)
		}
	}
	for _, permission := range []string{
		"s3:GetObject arn:aws:s3:::bc-1/*",
		"s3:DeleteObject arn:aws:s3:::bc-1/*",
		"s3:ListBucket arn:aws:s3:::bc-1",
	} {
		if got[permission] {
			t.Errorf("write-only access must not allow %q: %v", permission, got)
		}
	}
	if (BucketAccess{ObjectData: WriteOnly}).NeedsBucketListing() {
		t.Error("NeedsBucketListing must be false for write-only objectData")
	}
}

func TestBuildAnyGrantsNoAccess(t *testing.T) {
	raw, err := Build([]BucketAccess{{
		Bucket:         "bc-1",
		ObjectData:     None,
		ObjectMetadata: None,
		BucketMetadata: None,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if got := decode(t, raw); len(got.Statement) != 0 {
		t.Fatalf("ANY must grant no permissions, got %v", got.Statement)
	}
}

func TestBuildHonorsEachCategoryMode(t *testing.T) {
	raw, err := Build([]BucketAccess{{
		Bucket:         "bc-1",
		ObjectData:     ReadOnly,
		ObjectMetadata: WriteOnly,
		BucketMetadata: ReadWrite,
	}})
	if err != nil {
		t.Fatal(err)
	}
	got := allowed(decode(t, raw))
	for _, permission := range []string{
		"s3:GetObject arn:aws:s3:::bc-1/*",
		"s3:ListBucket arn:aws:s3:::bc-1",
		"s3:PutObjectTagging arn:aws:s3:::bc-1/*",
		"s3:GetBucketTagging arn:aws:s3:::bc-1",
		"s3:PutBucketTagging arn:aws:s3:::bc-1",
	} {
		if !got[permission] {
			t.Errorf("missing permission %q: %v", permission, got)
		}
	}
	for _, permission := range []string{
		"s3:PutObject arn:aws:s3:::bc-1/*",
		"s3:GetObjectTagging arn:aws:s3:::bc-1/*",
	} {
		if got[permission] {
			t.Errorf("unexpected permission %q: %v", permission, got)
		}
	}
}

func TestBuildNeverGrantsDangerousActions(t *testing.T) {
	raw, err := Build([]BucketAccess{{
		Bucket: "bc-1", ObjectData: ReadWrite, ObjectMetadata: ReadWrite, BucketMetadata: ReadWrite,
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, banned := range []string{"iam:", "PutBucketPolicy", "Acl", "ListAllMyBuckets", "ListBucketMultipartUploads", "ObjectVersion", "Location", `"*"`} {
		if strings.Contains(raw, banned) {
			t.Errorf("policy must not contain %q: %s", banned, raw)
		}
	}
}

func TestBuildMergesEquivalentStatementsAndPreservesPermissions(t *testing.T) {
	for _, bucketCount := range []int{1, 16, 64, 128} {
		t.Run(fmt.Sprintf("%d-buckets", bucketCount), func(t *testing.T) {
			accesses := make([]BucketAccess, bucketCount)
			want := make(map[string]bool)
			for i := range accesses {
				bucket := fmt.Sprintf("bc-%03d", i)
				accesses[i] = BucketAccess{
					Bucket:         bucket,
					ObjectData:     ReadWrite,
					ObjectMetadata: ReadWrite,
					BucketMetadata: ReadWrite,
				}
				resource := "arn:aws:s3:::" + bucket
				objectResource := resource + "/*"
				for _, action := range []string{
					"s3:AbortMultipartUpload",
					"s3:DeleteObject",
					"s3:GetObject",
					"s3:ListMultipartUploadParts",
					"s3:PutObject",
				} {
					want[action+" "+objectResource] = true
				}
				want["s3:ListBucket "+resource] = true
				for _, action := range []string{
					"s3:DeleteObjectTagging",
					"s3:GetObjectTagging",
					"s3:PutObjectTagging",
				} {
					want[action+" "+objectResource] = true
				}
				for _, action := range []string{
					"s3:GetBucketTagging",
					"s3:PutBucketTagging",
				} {
					want[action+" "+resource] = true
				}
			}

			raw, err := Build(accesses)
			if err != nil {
				t.Fatal(err)
			}
			doc := decode(t, raw)
			if got, wantStatements := len(doc.Statement), 4; got != wantStatements {
				t.Fatalf("got %d statements for %d equivalent buckets, want %d: %s", got, bucketCount, wantStatements, raw)
			}
			if got := allowed(doc); !mapsEqual(got, want) {
				t.Fatalf("permissions changed while merging statements:\ngot:  %v\nwant: %v", got, want)
			}

			reversed := append([]BucketAccess(nil), accesses...)
			for left, right := 0, len(reversed)-1; left < right; left, right = left+1, right-1 {
				reversed[left], reversed[right] = reversed[right], reversed[left]
			}
			reversedRaw, err := Build(reversed)
			if err != nil {
				t.Fatal(err)
			}
			if raw != reversedRaw {
				t.Fatalf("policy is not deterministic for input order:\nforward: %s\nreverse: %s", raw, reversedRaw)
			}
		})
	}
}

// TestResourcesEncodeInTheCompactForm checks the policy encoding of a Resource: a single
// resource is a string, several are an array, and none is null.
func TestResourcesEncodeInTheCompactForm(t *testing.T) {
	tests := []struct {
		name string
		in   resources
		want string
	}{
		{name: "none", in: nil, want: `null`},
		{name: "one", in: resources{"arn:aws:s3:::bc-1"}, want: `"arn:aws:s3:::bc-1"`},
		{
			name: "many",
			in:   resources{"arn:aws:s3:::bc-1", "arn:aws:s3:::bc-2"},
			want: `["arn:aws:s3:::bc-1","arn:aws:s3:::bc-2"]`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := json.Marshal(tc.in)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Fatalf("json = %s, want %s", got, tc.want)
			}
		})
	}
}

// TestResourcesDecodeEitherForm checks that a Resource is read in either form, and that
// any other JSON type is rejected.
func TestResourcesDecodeEitherForm(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    resources
		wantErr bool
	}{
		{name: "single string", raw: `"arn:aws:s3:::bc-1"`, want: resources{"arn:aws:s3:::bc-1"}},
		{
			name: "array",
			raw:  `["arn:aws:s3:::bc-1","arn:aws:s3:::bc-2"]`,
			want: resources{"arn:aws:s3:::bc-1", "arn:aws:s3:::bc-2"},
		},
		{name: "number", raw: `5`, wantErr: true},
		{name: "object", raw: `{"arn":"arn:aws:s3:::bc-1"}`, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got resources
			err := json.Unmarshal([]byte(tc.raw), &got)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("decoded %s as %v, want an error", tc.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("decoded %s as %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

func mapsEqual(left, right map[string]bool) bool {
	if len(left) != len(right) {
		return false
	}
	for key, value := range right {
		if left[key] != value {
			return false
		}
	}
	return true
}

// vbossAcceptedS3Actions lists the S3 policy actions Build may emit. Each one was accepted by
// VBOSS PutUserPolicy on a live testbed (9 Dec 2026). The one action the driver used to emit
// beyond these, s3:DeleteBucketTagging, is rejected as "not a valid action for this policy
// source", which made every bucketMetadata ReadWrite grant fail. Extend this list only after
// confirming VBOSS accepts the new action.
var vbossAcceptedS3Actions = map[string]bool{
	"s3:GetObject":                true,
	"s3:PutObject":                true,
	"s3:DeleteObject":             true,
	"s3:AbortMultipartUpload":     true,
	"s3:ListMultipartUploadParts": true,
	"s3:ListBucket":               true,
	"s3:GetObjectTagging":         true,
	"s3:PutObjectTagging":         true,
	"s3:DeleteObjectTagging":      true,
	"s3:GetBucketTagging":         true,
	"s3:PutBucketTagging":         true,
}

func TestBuildEmitsOnlyVBOSSAcceptedActions(t *testing.T) {
	modes := []Mode{None, ReadOnly, WriteOnly, ReadWrite}
	for _, data := range modes {
		for _, objectMetadata := range modes {
			for _, bucketMetadata := range modes {
				access := BucketAccess{
					Bucket: "bc-1", ObjectData: data, ObjectMetadata: objectMetadata, BucketMetadata: bucketMetadata,
				}
				raw, err := Build([]BucketAccess{access})
				if err != nil {
					t.Fatal(err)
				}
				for _, st := range decode(t, raw).Statement {
					for _, action := range st.Action {
						if !vbossAcceptedS3Actions[action] {
							t.Errorf("modes %d/%d/%d emit %q, which VBOSS does not accept: %s",
								data, objectMetadata, bucketMetadata, action, raw)
						}
					}
				}
			}
		}
	}
}

func TestBuildSeveralBuckets(t *testing.T) {
	raw, err := Build([]BucketAccess{
		{Bucket: "bc-1", ObjectData: ReadOnly},
		{Bucket: "bc-2", ObjectData: ReadWrite},
	})
	if err != nil {
		t.Fatal(err)
	}
	doc := decode(t, raw)
	sids := map[string]bool{}
	for _, st := range doc.Statement {
		if sids[st.Sid] {
			t.Errorf("duplicate Sid %q", st.Sid)
		}
		sids[st.Sid] = true
	}
	got := allowed(doc)
	if got["s3:PutObject arn:aws:s3:::bc-1/*"] {
		t.Error("bc-1 is read-only but allows PutObject")
	}
	if !got["s3:PutObject arn:aws:s3:::bc-2/*"] {
		t.Error("bc-2 is read-write but denies PutObject")
	}
}

func TestBuildNeedsABucket(t *testing.T) {
	if _, err := Build(nil); err == nil {
		t.Error("Build(nil) must fail")
	}
}

func TestBuildRejectsUnsupportedMode(t *testing.T) {
	for name, access := range map[string]BucketAccess{
		"object data":     {Bucket: "bc-1", ObjectData: Mode(99)},
		"object metadata": {Bucket: "bc-1", ObjectMetadata: Mode(99)},
		"bucket metadata": {Bucket: "bc-1", BucketMetadata: Mode(99)},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Build([]BucketAccess{access}); err == nil {
				t.Fatal("Build must reject an unsupported internal mode")
			}
		})
	}
}
