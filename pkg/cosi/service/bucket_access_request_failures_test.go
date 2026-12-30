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
	"testing"

	"go.uber.org/zap/zapcore"
	"google.golang.org/grpc/codes"

	cosi "sigs.k8s.io/container-object-storage-interface/proto"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/backend"
	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
)

// numberedBucketID returns a valid bucket name that is distinct for each index.
func numberedBucketID(i int) string {
	return fmt.Sprintf("bc-%08x-0000-0000-0000-%012x", i, i)
}

// accessRequestedBucket is a valid grant entry for bucket id that asks for no permissions.
func accessRequestedBucket(id string) *cosi.DriverGrantBucketAccessRequest_AccessRequestedBucket {
	return &cosi.DriverGrantBucketAccessRequest_AccessRequestedBucket{
		BucketId:                 id,
		ObjectDataAccessMode:     &cosi.AccessMode{Mode: cosi.AccessMode_ANY},
		ObjectMetadataAccessMode: &cosi.AccessMode{Mode: cosi.AccessMode_ANY},
		BucketMetadataAccessMode: &cosi.AccessMode{Mode: cosi.AccessMode_ANY},
	}
}

// TestGenerateBucketAccessIDRejectsUnusableRequests covers requests that phase one refuses
// before any backend call.
func TestGenerateBucketAccessIDRejectsUnusableRequests(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(req *cosi.DriverGenerateBucketAccessIdRequest)
		setup  func(ff *faultFixture)
		want   codes.Code
	}{
		{name: "azure protocol", want: codes.InvalidArgument, mutate: func(req *cosi.DriverGenerateBucketAccessIdRequest) {
			req.Protocol = &cosi.ObjectProtocol{Type: cosi.ObjectProtocol_AZURE}
		}},
		{name: "no ObjectStore parameter", want: codes.InvalidArgument, mutate: func(req *cosi.DriverGenerateBucketAccessIdRequest) {
			req.Parameters = nil
		}},
		{name: "ObjectStore unavailable", want: codes.Unavailable, setup: func(ff *faultFixture) {
			ff.prov.err = errInjected
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff := newFaultFixture()
			req := &cosi.DriverGenerateBucketAccessIdRequest{
				AccountName:        testUser,
				Protocol:           &cosi.ObjectProtocol{Type: cosi.ObjectProtocol_S3},
				AuthenticationType: &cosi.AuthenticationType{Type: cosi.AuthenticationType_KEY},
				Parameters:         testAccessParameters(),
			}
			if tc.mutate != nil {
				tc.mutate(req)
			}
			if tc.setup != nil {
				tc.setup(ff)
			}
			_, err := ff.srv.DriverGenerateBucketAccessId(context.Background(), req)
			wantCode(t, err, tc.want)
			if len(ff.be.calls) != 0 {
				t.Fatalf("phase 1 changed the backend: %v", ff.be.calls)
			}
		})
	}
}

// TestGrantRejectsUnsupportedProtocolBucketsOrParameters covers grant requests refused before
// the bucket check, the user lock, or any backend call.
func TestGrantRejectsUnsupportedProtocolBucketsOrParameters(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(req *cosi.DriverGrantBucketAccessRequest)
	}{
		{name: "azure protocol", mutate: func(req *cosi.DriverGrantBucketAccessRequest) {
			req.Protocol = &cosi.ObjectProtocol{Type: cosi.ObjectProtocol_AZURE}
		}},
		{name: "no ObjectStore parameter", mutate: func(req *cosi.DriverGrantBucketAccessRequest) {
			req.Parameters = map[string]string{}
		}},
		{name: "invalid bucket name", mutate: func(req *cosi.DriverGrantBucketAccessRequest) {
			req.Buckets[0].BucketId = "Bad_Bucket"
		}},
		{name: "more buckets than one access may name", mutate: func(req *cosi.DriverGrantBucketAccessRequest) {
			req.Buckets = nil
			for i := range cositypes.MaxBucketsPerAccess + 1 {
				req.Buckets = append(req.Buckets, accessRequestedBucket(numberedBucketID(i)))
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff := newFaultFixture()
			req := grantRequest()
			tc.mutate(req)
			_, err := ff.srv.DriverGrantBucketAccess(context.Background(), req)
			wantCode(t, err, codes.InvalidArgument)
			if len(ff.be.calls) != 0 || len(ff.be.users) != 0 {
				t.Fatalf("rejected grant changed the backend: %v", ff.be.calls)
			}
		})
	}
}

// TestGrantWithCanceledContextCreatesNothing checks that a grant canceled before it gets the
// user lock never reaches the backend.
func TestGrantWithCanceledContextCreatesNothing(t *testing.T) {
	ff := newFaultFixture()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := ff.srv.DriverGrantBucketAccess(ctx, grantRequest())
	wantCode(t, err, codes.Canceled)
	if len(ff.be.calls) != 0 || len(ff.creds.data) != 0 {
		t.Fatalf("canceled grant changed state: calls %v, stored %v", ff.be.calls, ff.creds.data)
	}
}

// TestGrantStopsWhenBucketCheckFails checks that no user is created when the object store
// cannot say whether the bucket exists.
func TestGrantStopsWhenBucketCheckFails(t *testing.T) {
	ff := newFaultFixture()
	ff.fb.faults["BucketExists"] = errInjected
	_, err := ff.srv.DriverGrantBucketAccess(context.Background(), grantRequest())
	wantCode(t, err, codes.Unavailable)
	if len(ff.be.users) != 0 {
		t.Fatal("a user was created although the bucket check failed")
	}
}

// TestGrantStopsWhenStoredCredentialCannotBeRead checks that an unreadable credential store
// is not mistaken for an empty one. Minting a key then would orphan the stored one.
func TestGrantStopsWhenStoredCredentialCannotBeRead(t *testing.T) {
	ff := newFaultFixture()
	ff.fc.getErr = errInjected
	_, err := ff.srv.DriverGrantBucketAccess(context.Background(), grantRequest())
	wantCode(t, err, codes.Unavailable)
	if len(ff.be.calls) != 0 {
		t.Fatalf("grant changed the backend while the credential was unreadable: %v", ff.be.calls)
	}
}

// TestGrantFirstCallStopsAtAnyFailedStep covers a grant that fails before a key is issued.
// Nothing is stored and no key is minted, so COSI can retry from the start.
func TestGrantFirstCallStopsAtAnyFailedStep(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(ff *faultFixture)
	}{
		{name: "user cannot be created", setup: func(ff *faultFixture) {
			ff.fb.faults["CreateUser"] = errInjected
		}},
		{name: "policy cannot be set", setup: func(ff *faultFixture) {
			ff.fb.faults["PutUserPolicy"] = errInjected
		}},
		{name: "existing keys cannot be listed", setup: func(ff *faultFixture) {
			ff.fb.faults["ListAccessKeys"] = errInjected
		}},
		{name: "stray key cannot be deleted", setup: func(ff *faultFixture) {
			ff.be.users[testUser] = &fakeUser{keys: map[string]string{"AKIASTRAY": "stray-secret"}}
			ff.fb.faults["DeleteAccessKey"] = errInjected
		}},
		{name: "key cannot be created", setup: func(ff *faultFixture) {
			ff.fb.faults["CreateAccessKey"] = errInjected
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff := newFaultFixture()
			tc.setup(ff)
			_, err := ff.srv.DriverGrantBucketAccess(context.Background(), grantRequest())
			wantCode(t, err, codes.Unavailable)
			if _, ok := ff.creds.data[testUser]; ok {
				t.Fatal("a credential was stored for a grant that failed")
			}
			if n := ff.be.count("CreateAccessKey"); n != 0 {
				t.Fatalf("a failed grant minted %d keys", n)
			}
		})
	}
}

// TestGrantLogsKeyThatCannotBeRemovedAfterStoreFailure covers a key that was minted but could
// neither be stored nor removed. The driver logs it, so an operator can find the stray key.
func TestGrantLogsKeyThatCannotBeRemovedAfterStoreFailure(t *testing.T) {
	ff := newFaultFixture()
	logs := ff.logTo(zapcore.WarnLevel)
	ff.creds.putErr = errInjected
	ff.fb.faults["DeleteAccessKey"] = errInjected

	_, err := ff.srv.DriverGrantBucketAccess(context.Background(), grantRequest())
	wantCode(t, err, codes.Unavailable)
	if n := logs.FilterMessage("unable to remove unstored access key").Len(); n != 1 {
		t.Fatalf("logged %d warnings about the unremovable key, want 1", n)
	}
}

// TestGrantProbeStopsWhenRequestIsCanceled checks that a canceled grant returns at once and
// keeps the key it stored, so the retry reuses that key instead of minting another.
func TestGrantProbeStopsWhenRequestIsCanceled(t *testing.T) {
	ff := newFaultFixture()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ff.fb.onProbe = cancel
	ff.fb.faults["Probe"] = backend.ErrBadCredentials

	_, err := ff.srv.DriverGrantBucketAccess(ctx, grantRequest())
	wantCode(t, err, codes.Canceled)
	stored, ok := ff.creds.data[testUser]
	if !ok {
		t.Fatal("the key must stay stored after a canceled grant")
	}

	delete(ff.fb.faults, "Probe")
	ff.fb.onProbe = nil
	if got := ff.grantKeyID(t, grantRequest()); got != stored.AccessKeyID {
		t.Fatalf("retry issued %s, want the stored %s", got, stored.AccessKeyID)
	}
	if n := ff.be.count("CreateAccessKey"); n != 1 {
		t.Fatalf("CreateAccessKey calls = %d, want 1", n)
	}
}

// TestGrantRepeatStopsWhenStateCannotBeRead covers a repeat grant that cannot finish checking
// the stored key and policy. It must neither mint a second key nor replace the stored one.
func TestGrantRepeatStopsWhenStateCannotBeRead(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(ff *faultFixture)
	}{
		{name: "stale key cannot be deleted", setup: func(ff *faultFixture) {
			ff.be.users[testUser].keys["AKIASTRAY"] = "stray-secret"
			ff.fb.faults["DeleteAccessKey"] = errInjected
		}},
		{name: "keys cannot be listed", setup: func(ff *faultFixture) {
			ff.fb.faults["ListAccessKeys"] = errInjected
		}},
		{name: "policy cannot be read", setup: func(ff *faultFixture) {
			ff.fb.faults["GetUserPolicy"] = errInjected
		}},
		{name: "policy cannot be repaired", setup: func(ff *faultFixture) {
			ff.be.users[testUser].policy = "tampered"
			ff.fb.faults["PutUserPolicy"] = errInjected
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff := newFaultFixture()
			firstKey := ff.grantKeyID(t, grantRequest())
			tc.setup(ff)

			_, err := ff.srv.DriverGrantBucketAccess(context.Background(), grantRequest())
			wantCode(t, err, codes.Unavailable)
			if got := ff.creds.data[testUser].AccessKeyID; got != firstKey {
				t.Fatalf("stored key = %s, want the issued %s", got, firstKey)
			}
			if n := ff.be.count("CreateAccessKey"); n != 1 {
				t.Fatalf("CreateAccessKey calls = %d, want only the first grant's", n)
			}
		})
	}
}

// TestGrantRepeatRepairsMissingOrUnreadablePolicy covers a policy that was removed, or cannot
// be read, on a repeat grant. The grant restores the policy and returns the same key.
func TestGrantRepeatRepairsMissingOrUnreadablePolicy(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(ff *faultFixture)
	}{
		{name: "policy removed outside COSI", setup: func(ff *faultFixture) {
			ff.be.users[testUser].policy = ""
		}},
		{name: "policy document unreadable", setup: func(ff *faultFixture) {
			ff.fb.faults["GetUserPolicy"] = backend.ErrInvalidDocument
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff := newFaultFixture()
			firstKey := ff.grantKeyID(t, grantRequest())
			tc.setup(ff)
			ff.be.calls = nil

			if got := ff.grantKeyID(t, grantRequest()); got != firstKey {
				t.Fatalf("repeat grant issued %s, want the stored %s", got, firstKey)
			}
			if n := ff.be.count("PutUserPolicy"); n != 1 {
				t.Fatalf("PutUserPolicy calls = %d, want the policy restored once", n)
			}
		})
	}
}

// TestRevokeRejectsUnsupportedRequests covers revokes refused before any backend call. The
// access they name stays in place.
func TestRevokeRejectsUnsupportedRequests(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(req *cosi.DriverRevokeBucketAccessRequest)
	}{
		{name: "azure protocol", mutate: func(req *cosi.DriverRevokeBucketAccessRequest) {
			req.Protocol = &cosi.ObjectProtocol{Type: cosi.ObjectProtocol_AZURE}
		}},
		{name: "service account authentication", mutate: func(req *cosi.DriverRevokeBucketAccessRequest) {
			req.AuthenticationType = &cosi.AuthenticationType{Type: cosi.AuthenticationType_SERVICE_ACCOUNT}
		}},
		{name: "no ObjectStore parameter", mutate: func(req *cosi.DriverRevokeBucketAccessRequest) {
			req.Parameters = map[string]string{}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff := newFaultFixture()
			ff.grantKeyID(t, grantRequest())
			req := revokeRequest()
			tc.mutate(req)

			_, err := ff.srv.DriverRevokeBucketAccess(context.Background(), req)
			wantCode(t, err, codes.InvalidArgument)
			if len(ff.be.users) != 1 || len(ff.creds.data) != 1 {
				t.Fatalf("rejected revoke removed access: users %d, stored %d", len(ff.be.users), len(ff.creds.data))
			}
		})
	}
}

// TestRevokeWithCanceledContextRemovesNothing checks that a revoke canceled before it gets the
// user lock changes neither the backend nor the stored credential.
func TestRevokeWithCanceledContextRemovesNothing(t *testing.T) {
	ff := newFaultFixture()
	ff.grantKeyID(t, grantRequest())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := ff.srv.DriverRevokeBucketAccess(ctx, revokeRequest())
	wantCode(t, err, codes.Canceled)
	if len(ff.be.users) != 1 || len(ff.creds.data) != 1 {
		t.Fatal("a canceled revoke removed access")
	}
}

// TestRevokeIsRetryableAfterAnyStepFails checks that a failed revoke keeps the stored
// credential, so a retry can still find every key and finish the job.
func TestRevokeIsRetryableAfterAnyStepFails(t *testing.T) {
	for _, tc := range []struct {
		name      string
		breakStep func(ff *faultFixture)
	}{
		{name: "keys cannot be listed", breakStep: func(ff *faultFixture) {
			ff.fb.faults["ListAccessKeys"] = errInjected
		}},
		{name: "key cannot be deleted", breakStep: func(ff *faultFixture) {
			ff.fb.faults["DeleteAccessKey"] = errInjected
		}},
		{name: "policy cannot be deleted", breakStep: func(ff *faultFixture) {
			ff.fb.faults["DeleteUserPolicy"] = errInjected
		}},
		{name: "user cannot be deleted", breakStep: func(ff *faultFixture) {
			ff.fb.faults["DeleteUser"] = errInjected
		}},
		{name: "stored credential cannot be deleted", breakStep: func(ff *faultFixture) {
			ff.fc.deleteErr = errInjected
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff := newFaultFixture()
			ff.grantKeyID(t, grantRequest())
			tc.breakStep(ff)

			_, err := ff.srv.DriverRevokeBucketAccess(context.Background(), revokeRequest())
			wantCode(t, err, codes.Unavailable)
			if _, ok := ff.creds.data[testUser]; !ok {
				t.Fatal("the stored credential was dropped while the revoke was unfinished")
			}

			ff.fb.faults = map[string]error{}
			ff.fc.deleteErr = nil
			if _, err := ff.srv.DriverRevokeBucketAccess(context.Background(), revokeRequest()); err != nil {
				t.Fatalf("retry after the fault cleared: %v", err)
			}
			if len(ff.be.users) != 0 || len(ff.creds.data) != 0 {
				t.Fatal("the retry left the user or the stored credential behind")
			}
		})
	}
}

// TestSamePolicyFailsClosedForMalformedDocuments checks that a stored document the driver
// cannot read never matches the wanted one. The policy is rewritten rather than trusted.
func TestSamePolicyFailsClosedForMalformedDocuments(t *testing.T) {
	want := `{"Version":"2012-10-17","Statement":[{"Sid":"S0","Effect":"Allow","Action":["s3:GetObject"],"Resource":"arn:aws:s3:::b/*"}]}`
	for _, tc := range []struct {
		name string
		doc  string
	}{
		{name: "not JSON", doc: `not-json`},
		{name: "no statement list", doc: `{"Version":"2012-10-17"}`},
		{name: "statement is not an object", doc: `{"Statement":["S0"]}`},
		{name: "statement without Resource", doc: `{"Statement":[{"Sid":"S0","Effect":"Allow","Action":["s3:GetObject"]}]}`},
		{name: "Sid is not a string", doc: `{"Statement":[{"Sid":7,"Effect":"Allow","Action":["s3:GetObject"],"Resource":"arn:aws:s3:::b/*"}]}`},
		{name: "Action is a number", doc: `{"Statement":[{"Sid":"S0","Effect":"Allow","Action":5,"Resource":"arn:aws:s3:::b/*"}]}`},
		{name: "Action list holds a number", doc: `{"Statement":[{"Sid":"S0","Effect":"Allow","Action":[5],"Resource":"arn:aws:s3:::b/*"}]}`},
		{name: "Action list holds a number beside a valid action", doc: `{"Statement":[{"Sid":"S0","Effect":"Allow","Action":["s3:GetObject",5],"Resource":"arn:aws:s3:::b/*"}]}`},
		{name: "Resource is a number", doc: `{"Statement":[{"Sid":"S0","Effect":"Allow","Action":["s3:GetObject"],"Resource":5}]}`},
		{name: "Resource list holds a number", doc: `{"Statement":[{"Sid":"S0","Effect":"Allow","Action":["s3:GetObject"],"Resource":[5]}]}`},
		{name: "Resource list holds a number beside a valid resource", doc: `{"Statement":[{"Sid":"S0","Effect":"Allow","Action":["s3:GetObject"],"Resource":["arn:aws:s3:::b/*",5]}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if samePolicy(want, tc.doc) || samePolicy(tc.doc, want) {
				t.Fatalf("malformed document compared equal to a valid one: %s", tc.doc)
			}
		})
	}
}

// TestSamePolicyTreatsSingleActionAsList checks that an action written as one string means
// the same as a one-element list, since IAM policy documents accept both forms.
func TestSamePolicyTreatsSingleActionAsList(t *testing.T) {
	single := `{"Statement":[{"Sid":"S0","Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::b/*"}]}`
	list := `{"Statement":[{"Sid":"S0","Effect":"Allow","Action":["s3:GetObject"],"Resource":["arn:aws:s3:::b/*"]}]}`
	if !samePolicy(single, list) {
		t.Fatal("a single-string action must equal the one-element list")
	}
}
