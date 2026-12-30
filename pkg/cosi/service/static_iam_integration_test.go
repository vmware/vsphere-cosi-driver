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
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	cosi "sigs.k8s.io/container-object-storage-interface/proto"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/backend"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/store"
	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
	iamfake "sigs.k8s.io/vsphere-cosi-driver/test/fakes/iam"
)

// staticS3Stub models bucket existence and non-empty deletion. It does not
// authenticate S3 requests or enforce IAM policies; IAM policy contents and
// key lifecycle are asserted separately through the in-memory IAM server.
type staticS3Stub struct {
	mu       sync.Mutex
	buckets  map[string]bool
	nonEmpty map[string]bool
	deletes  int
}

func (s *staticS3Stub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	bucket, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	switch {
	case r.Method == http.MethodPut:
		s.buckets[bucket] = true
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodHead:
		if !s.buckets[bucket] {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
		if !s.buckets[bucket] {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `<Error><Code>NoSuchBucket</Code></Error>`)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>`+bucket+`</Name><KeyCount>0</KeyCount><MaxKeys>1</MaxKeys><IsTruncated>false</IsTruncated></ListBucketResult>`)
	case r.Method == http.MethodDelete:
		s.deletes++
		if !s.buckets[bucket] {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `<Error><Code>NoSuchBucket</Code></Error>`)
			return
		}
		if s.nonEmpty[bucket] {
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `<Error><Code>BucketNotEmpty</Code><Message>bucket is not empty</Message></Error>`)
			return
		}
		delete(s.buckets, bucket)
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "unexpected S3 request", http.StatusInternalServerError)
	}
}

func (s *staticS3Stub) setNonEmpty(bucket string, nonEmpty bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nonEmpty[bucket] = nonEmpty
}

func (s *staticS3Stub) snapshot(bucket string) (bool, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buckets[bucket], s.deletes
}

type staticIAMFixture struct {
	iam    *iamfake.Server
	s3     *staticS3Stub
	client *dynamicfake.FakeDynamicClient
	server *ProvisionerServer
	creds  *fakeCreds
	params map[string]string
}

func newStaticIAMFixture(t *testing.T) *staticIAMFixture {
	t.Helper()
	iamServer := iamfake.New(t, iamfake.WithAdminCredentials(iamFakeAdminKey, iamFakeAdminSecret))
	s3Stub := &staticS3Stub{buckets: map[string]bool{}, nonEmpty: map[string]bool{}}
	s3Server := httptest.NewServer(s3Stub)
	t.Cleanup(s3Server.Close)
	be, err := backend.NewObjectStoreBackend(&store.ServiceConfig{
		AccessKey: iamFakeAdminKey, SecretKey: iamFakeAdminSecret,
		IAMEndpoint: iamServer.URL(), S3Endpoint: s3Server.URL, Region: "us-east-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	params := map[string]string{"objectStore": "stores/store-a", "project": "project-a"}
	oldUID := strings.TrimPrefix(testBucket, "bc-")
	source := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "objectstorage.k8s.io/v1alpha2", "kind": "Bucket",
		"metadata": map[string]interface{}{"name": testBucket, "uid": "source-uid", "resourceVersion": "1"},
		"spec": map[string]interface{}{"driverName": cositypes.Name, "deletionPolicy": "Retain",
			"parameters":     map[string]interface{}{"objectStore": params["objectStore"], "project": params["project"]},
			"bucketClaimRef": map[string]interface{}{"name": "old-claim", "namespace": "origin", "uid": oldUID}},
		"status": map[string]interface{}{"bucketID": testBucket},
	}}
	static := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "objectstorage.k8s.io/v1alpha2", "kind": "Bucket",
		"metadata": map[string]interface{}{"name": "static-bucket", "uid": "static-uid", "resourceVersion": "1"},
		"spec": map[string]interface{}{"driverName": cositypes.Name, "deletionPolicy": "Delete", "existingBucketID": testBucket,
			"parameters":     map[string]interface{}{"objectStore": params["objectStore"], "project": params["project"]},
			"bucketClaimRef": map[string]interface{}{"name": "static-claim", "namespace": "consumer", "uid": "claim-uid"}},
		"status": map[string]interface{}{"bucketID": testBucket},
	}}
	claim := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "objectstorage.k8s.io/v1alpha2", "kind": "BucketClaim",
		"metadata": map[string]interface{}{"name": "static-claim", "namespace": "consumer", "uid": "claim-uid"},
		"status":   map[string]interface{}{"boundBucketName": "static-bucket"},
	}}
	access := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "objectstorage.k8s.io/v1alpha2", "kind": "BucketAccess",
		"metadata": map[string]interface{}{"name": "access", "namespace": "consumer", "uid": strings.TrimPrefix(testUser, "ba-")},
		"spec":     map[string]interface{}{"bucketClaims": []interface{}{map[string]interface{}{"bucketClaimName": "static-claim"}}},
		"status": map[string]interface{}{"accountID": testUser, "accessedBuckets": []interface{}{
			map[string]interface{}{"bucketID": testBucket, "bucketName": "static-bucket", "bucketClaimName": "static-claim"},
		}},
	}}
	ns := func(name string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "v1", "kind": "Namespace",
			"metadata": map[string]interface{}{"name": name, "labels": map[string]interface{}{defaultProjectLabel: "project-a"}}}}
	}
	policy := func(namespace string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "objectstorage.vsphere.vmware.com/v1alpha1", "kind": "ObjectStoreAccessPolicy",
			"metadata": map[string]interface{}{"name": "default", "namespace": namespace},
			"spec":     map[string]interface{}{"allowedObjectStore": []interface{}{map[string]interface{}{"name": "store-a", "namespace": "stores"}}},
		}}
	}
	listKinds := map[schema.GroupVersionResource]string{
		bucketGVR: "BucketList", {Group: "objectstorage.k8s.io", Version: "v1alpha2", Resource: "bucketaccesses"}: "BucketAccessList",
	}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds,
		source, static, claim, access, ns("origin"), ns("consumer"), policy("origin"), policy("consumer"))
	creds := &fakeCreds{data: map[string]store.Credential{}}
	srv := NewProvisionerServer(zap.NewNop().Sugar(), &fakeProvider{backend: be}, creds,
		WithProbeTimeout(time.Second), WithProbeInterval(time.Millisecond), WithBucketClaimAuthorizer(NewBucketClaimAuthorizer(client)))
	return &staticIAMFixture{iam: iamServer, s3: s3Stub, client: client, server: srv, creds: creds, params: params}
}

func (f *staticIAMFixture) createRetainedSource(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	_, err := f.server.DriverCreateBucket(ctx, &cosi.DriverCreateBucketRequest{BucketId: testBucket, Parameters: f.params})
	if err != nil {
		t.Fatalf("create COSI source bucket: %v", err)
	}
	source, err := f.client.Resource(bucketGVR).Get(ctx, testBucket, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	source.SetAnnotations(map[string]string{"objectstorage.k8.io/bucketclaim-being-deleted": ""})
	if _, err := f.client.Resource(bucketGVR).Update(ctx, source, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	// The source Bucket name equals the backend ID. Its namespace no longer
	// authorizes the store, so using it as the grant target would fail.
	if err := f.client.Resource(objectStoreAccessPolicyGVR).Namespace("origin").Delete(ctx, "default", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
}

func (f *staticIAMFixture) adopt(t *testing.T) {
	t.Helper()
	resp, err := f.server.DriverGetBucket(context.Background(), &cosi.DriverGetBucketRequest{BucketId: testBucket, Parameters: f.params})
	if err != nil || resp.GetBucketInfo().GetS3().GetBucketName() != testBucket {
		t.Fatalf("static lookup = %v, %v", resp, err)
	}
}

func (f *staticIAMFixture) markStaticDeleting(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	bucket, err := f.client.Resource(bucketGVR).Get(ctx, "static-bucket", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	bucket.SetAnnotations(map[string]string{"objectstorage.k8.io/bucketclaim-being-deleted": ""})
	if err := unstructured.SetNestedField(bucket.Object, "2026-01-01T00:00:00Z", "metadata", "deletionTimestamp"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.client.Resource(bucketGVR).Update(ctx, bucket, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func (f *staticIAMFixture) configureExternalStaticBucket(t *testing.T, bucketID string) {
	t.Helper()
	ctx := context.Background()
	if err := f.client.Resource(bucketGVR).Delete(ctx, testBucket, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	static, err := f.client.Resource(bucketGVR).Get(ctx, "static-bucket", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(static.Object, bucketID, "spec", "existingBucketID"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(static.Object, bucketID, "status", "bucketID"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.client.Resource(bucketGVR).Update(ctx, static, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	accessGVR := schema.GroupVersionResource{Group: "objectstorage.k8s.io", Version: "v1alpha2", Resource: "bucketaccesses"}
	access, err := f.client.Resource(accessGVR).Namespace("consumer").Get(ctx, "access", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	accessed, _, _ := unstructured.NestedSlice(access.Object, "status", "accessedBuckets")
	entry := accessed[0].(map[string]interface{})
	entry["bucketID"] = bucketID
	if err := unstructured.SetNestedSlice(access.Object, accessed, "status", "accessedBuckets"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.client.Resource(accessGVR).Namespace("consumer").Update(ctx, access, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	f.s3.mu.Lock()
	f.s3.buckets[bucketID] = true
	f.s3.mu.Unlock()
}

func TestExternalStaticIAMUsesObjectStorePolicyAndDeletesOnlyWhenAuthorized(t *testing.T) {
	const externalBucket = "partner-archive"

	t.Run("bucket name in listed ObjectStore is permitted", func(t *testing.T) {
		f := newStaticIAMFixture(t)
		f.configureExternalStaticBucket(t, externalBucket)
		_, err := f.server.DriverGetBucket(context.Background(), &cosi.DriverGetBucketRequest{BucketId: externalBucket, Parameters: f.params})
		if err != nil {
			t.Fatalf("external bucket name in allowed ObjectStore was denied: %v", err)
		}
	})

	t.Run("external bucket grant is scoped and Delete retries", func(t *testing.T) {
		f := newStaticIAMFixture(t)
		f.configureExternalStaticBucket(t, externalBucket)
		if _, err := f.server.DriverGetBucket(context.Background(), &cosi.DriverGetBucketRequest{BucketId: externalBucket, Parameters: f.params}); err != nil {
			t.Fatalf("listed external lookup: %v", err)
		}
		grant := grantRequest(cosi.AccessMode_READ_WRITE)
		grant.Buckets[0].BucketId = externalBucket
		grant.Parameters = f.params
		if _, err := f.server.DriverGrantBucketAccess(context.Background(), grant); err != nil {
			t.Fatalf("listed external grant: %v", err)
		}
		doc, ok := f.iam.Policy(testUser, cositypes.AccessPolicyName)
		if !ok || !strings.Contains(doc, "arn:aws:s3:::"+externalBucket) || strings.Contains(doc, "arn:aws:s3:::"+testBucket) {
			t.Fatalf("IAM policy is not scoped to the external bucket: %s", doc)
		}

		f.s3.setNonEmpty(externalBucket, true)
		f.markStaticDeleting(t)
		deleteReq := &cosi.DriverDeleteBucketRequest{BucketId: externalBucket, Parameters: f.params}
		_, err := f.server.DriverDeleteBucket(context.Background(), deleteReq)
		wantCode(t, err, codes.FailedPrecondition)
		if exists, _ := f.s3.snapshot(externalBucket); !exists {
			t.Fatal("non-empty external bucket was deleted")
		}

		f.s3.setNonEmpty(externalBucket, false)
		if _, err := f.server.DriverDeleteBucket(context.Background(), deleteReq); err != nil {
			t.Fatalf("retry Delete after emptying external bucket: %v", err)
		}
		if exists, deletes := f.s3.snapshot(externalBucket); exists || deletes != 2 {
			t.Fatalf("Delete retry result: exists=%v delete attempts=%d", exists, deletes)
		}
	})

	t.Run("bucket in ObjectStore outside policy is denied", func(t *testing.T) {
		f := newStaticIAMFixture(t)
		f.configureExternalStaticBucket(t, externalBucket)
		policy, err := f.client.Resource(objectStoreAccessPolicyGVR).Namespace("consumer").Get(
			context.Background(), "default", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if err := unstructured.SetNestedSlice(policy.Object, []interface{}{
			map[string]interface{}{"name": "store-b", "namespace": "stores"},
		}, "spec", "allowedObjectStore"); err != nil {
			t.Fatal(err)
		}
		if _, err := f.client.Resource(objectStoreAccessPolicyGVR).Namespace("consumer").Update(
			context.Background(), policy, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		_, err = f.server.DriverGetBucket(context.Background(), &cosi.DriverGetBucketRequest{
			BucketId: externalBucket, Parameters: f.params,
		})
		wantCode(t, err, codes.PermissionDenied)
		if len(f.iam.Calls()) != 0 {
			t.Fatal("external bucket outside the authorized ObjectStore reached IAM")
		}
		if exists, deletes := f.s3.snapshot(externalBucket); !exists || deletes != 0 {
			t.Fatalf("denied external bucket was mutated: exists=%v deletes=%d", exists, deletes)
		}
	})
}

func TestStaticIAMLifecycleAuthorizationRetryRevokeAndDeletion(t *testing.T) {
	f := newStaticIAMFixture(t)
	f.createRetainedSource(t)
	f.adopt(t)
	ctx := context.Background()
	req := grantRequest(cosi.AccessMode_READ_WRITE)
	req.Parameters = f.params
	first, err := f.server.DriverGrantBucketAccess(ctx, req)
	if err != nil {
		t.Fatalf("static grant: %v", err)
	}
	key := first.GetCredentials().GetS3().GetAccessKeyId()
	if key == "" || !slices.Equal(f.iam.AccessKeyIDs(testUser), []string{key}) {
		t.Fatalf("IAM did not persist exactly one issued key")
	}
	doc, ok := f.iam.Policy(testUser, cositypes.AccessPolicyName)
	if !ok || !json.Valid([]byte(doc)) || !strings.Contains(doc, "arn:aws:s3:::"+testBucket) {
		t.Fatalf("IAM policy does not scope the adopted backend bucket: %q", doc)
	}
	// Simulate a driver restart while retaining the backing credential store.
	f.server = NewProvisionerServer(zap.NewNop().Sugar(), f.server.backends, f.creds,
		WithProbeTimeout(time.Second), WithProbeInterval(time.Millisecond),
		WithBucketClaimAuthorizer(NewBucketClaimAuthorizer(f.client)))
	second, err := f.server.DriverGrantBucketAccess(ctx, req)
	if err != nil || second.GetCredentials().GetS3().GetAccessKeyId() != key || len(f.iam.AccessKeyIDs(testUser)) != 1 {
		t.Fatalf("grant retry did not reuse the one key: %v", err)
	}
	if err := f.client.Resource(objectStoreAccessPolicyGVR).Namespace("consumer").Delete(ctx, "default", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	_, err = f.server.DriverGrantBucketAccess(ctx, req)
	wantCode(t, err, codes.PermissionDenied)
	if !slices.Equal(f.iam.AccessKeyIDs(testUser), []string{key}) {
		t.Fatal("denied retry changed IAM keys")
	}
	revoke := revokeRequest()
	revoke.Parameters = f.params
	if _, err := f.server.DriverRevokeBucketAccess(ctx, revoke); err != nil {
		t.Fatalf("revoke after policy removal: %v", err)
	}
	if len(f.iam.Users()) != 0 || len(f.creds.data) != 0 {
		t.Fatal("revoke left IAM or credential state")
	}
	f.markStaticDeleting(t)
	f.s3.setNonEmpty(testBucket, true)
	del := &cosi.DriverDeleteBucketRequest{BucketId: testBucket, Parameters: f.params}
	_, err = f.server.DriverDeleteBucket(ctx, del)
	wantCode(t, err, codes.FailedPrecondition)
	if exists, _ := f.s3.snapshot(testBucket); !exists {
		t.Fatal("non-empty bucket was deleted")
	}
	source, err := f.client.Resource(bucketGVR).Get(ctx, testBucket, metav1.GetOptions{})
	if err != nil || source.GetAnnotations()[staticBindingAnnotation] != "deleting:static-bucket/static-uid" {
		t.Fatalf("deletion intent was not recorded: %v", err)
	}
	f.s3.setNonEmpty(testBucket, false)
	if _, err := f.server.DriverDeleteBucket(ctx, del); err != nil {
		t.Fatalf("delete after emptying: %v", err)
	}
	if _, err := f.server.DriverDeleteBucket(ctx, del); err != nil {
		t.Fatalf("delete retry: %v", err)
	}
	if exists, _ := f.s3.snapshot(testBucket); exists {
		t.Fatal("empty bucket remains")
	}
}

func TestStaticIAMRejectsInvalidBindingsBeforeCreatingCredentials(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, f *staticIAMFixture)
		want   codes.Code
	}{
		{name: "claim UID replaced", want: codes.FailedPrecondition, mutate: func(t *testing.T, f *staticIAMFixture) {
			gvr := schema.GroupVersionResource{Group: "objectstorage.k8s.io", Version: "v1alpha2", Resource: "bucketclaims"}
			claim, err := f.client.Resource(gvr).Namespace("consumer").Get(context.Background(), "static-claim", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			claim.SetUID("replacement")
			if _, err := f.client.Resource(gvr).Namespace("consumer").Update(context.Background(), claim, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "consumer project changed", want: codes.PermissionDenied, mutate: func(t *testing.T, f *staticIAMFixture) {
			gvr := schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
			ns, err := f.client.Resource(gvr).Get(context.Background(), "consumer", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			ns.SetLabels(map[string]string{defaultProjectLabel: "other-project"})
			if _, err := f.client.Resource(gvr).Update(context.Background(), ns, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "source reserved for another Bucket", want: codes.FailedPrecondition, mutate: func(t *testing.T, f *staticIAMFixture) {
			source, err := f.client.Resource(bucketGVR).Get(context.Background(), testBucket, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			annotations := source.GetAnnotations()
			annotations[staticBindingAnnotation] = "other-bucket/other-uid"
			source.SetAnnotations(annotations)
			if _, err := f.client.Resource(bucketGVR).Update(context.Background(), source, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "consumer policy removed", want: codes.PermissionDenied, mutate: func(t *testing.T, f *staticIAMFixture) {
			if err := f.client.Resource(objectStoreAccessPolicyGVR).Namespace("consumer").Delete(context.Background(), "default", metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStaticIAMFixture(t)
			f.createRetainedSource(t)
			f.adopt(t)
			tc.mutate(t, f)
			before := len(f.iam.Calls())
			req := grantRequest(cosi.AccessMode_READ_WRITE)
			req.Parameters = f.params
			_, err := f.server.DriverGrantBucketAccess(context.Background(), req)
			wantCode(t, err, tc.want)
			if len(f.iam.Calls()) != before || len(f.iam.Users()) != 0 || len(f.creds.data) != 0 {
				t.Fatal("rejected grant made IAM calls or created credentials")
			}
		})
	}
}

func TestStaticIAMFailedKeyCreationRecoversWithoutLeakingKeys(t *testing.T) {
	f := newStaticIAMFixture(t)
	f.createRetainedSource(t)
	f.adopt(t)
	f.iam.InjectFault(iamfake.Fault{Action: "CreateAccessKey", Code: "LimitExceeded", Times: 1})
	req := grantRequest(cosi.AccessMode_READ_WRITE)
	req.Parameters = f.params
	_, err := f.server.DriverGrantBucketAccess(context.Background(), req)
	wantCode(t, err, codes.ResourceExhausted)
	if len(f.iam.AccessKeyIDs(testUser)) != 0 || len(f.creds.data) != 0 {
		t.Fatal("failed key creation left a key or stored credential")
	}
	resp, err := f.server.DriverGrantBucketAccess(context.Background(), req)
	if err != nil {
		t.Fatalf("retry after IAM failure: %v", err)
	}
	key := resp.GetCredentials().GetS3().GetAccessKeyId()
	if key == "" || !slices.Equal(f.iam.AccessKeyIDs(testUser), []string{key}) {
		t.Fatal("retry did not converge to one IAM key")
	}
	revoke := revokeRequest()
	revoke.Parameters = f.params
	if _, err := f.server.DriverRevokeBucketAccess(context.Background(), revoke); err != nil {
		t.Fatalf("revoke after recovery: %v", err)
	}
	if len(f.iam.Users()) != 0 || len(f.creds.data) != 0 {
		t.Fatal("revoke after recovery left credentials")
	}
}

func TestStaticIAMRejectsDuplicateAdoptionAndPreservesSource(t *testing.T) {
	f := newStaticIAMFixture(t)
	f.createRetainedSource(t)
	ctx := context.Background()
	static, err := f.client.Resource(bucketGVR).Get(ctx, "static-bucket", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	static.SetName("duplicate-static")
	static.SetUID("duplicate-uid")
	static.SetResourceVersion("")
	if _, err := f.client.Resource(bucketGVR).Create(ctx, static, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	_, err = f.server.DriverGetBucket(ctx, &cosi.DriverGetBucketRequest{BucketId: testBucket, Parameters: f.params})
	wantCode(t, err, codes.FailedPrecondition)
	source, err := f.client.Resource(bucketGVR).Get(ctx, testBucket, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if source.GetAnnotations()[staticBindingAnnotation] != "" {
		t.Fatal("ambiguous adoption reserved the source")
	}
	if exists, deletes := f.s3.snapshot(testBucket); !exists || deletes != 0 || len(f.iam.Users()) != 0 {
		t.Fatalf("ambiguous adoption changed backend state: exists=%v deletes=%d", exists, deletes)
	}
}

func TestStaticIAMRetainLeavesCOSIBackendAndReusesCredential(t *testing.T) {
	f := newStaticIAMFixture(t)
	f.createRetainedSource(t)
	f.adopt(t)
	ctx := context.Background()
	req := grantRequest(cosi.AccessMode_READ_WRITE)
	req.Parameters = f.params
	resp, err := f.server.DriverGrantBucketAccess(ctx, req)
	if err != nil {
		t.Fatalf("grant: %v", err)
	}
	key := resp.GetCredentials().GetS3().GetAccessKeyId()
	if _, err := f.server.DriverGrantBucketAccess(ctx, req); err != nil || !slices.Equal(f.iam.AccessKeyIDs(testUser), []string{key}) {
		t.Fatalf("repeat grant changed IAM keys: %v", err)
	}
	revoke := revokeRequest()
	revoke.Parameters = f.params
	if _, err := f.server.DriverRevokeBucketAccess(ctx, revoke); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if exists, deletes := f.s3.snapshot(testBucket); !exists || deletes != 0 {
		t.Fatalf("Retain workflow touched backend bucket: exists=%v deletes=%d", exists, deletes)
	}
}

func TestStaticIAMAccessModePolicies(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mode    cosi.AccessMode_Mode
		wantGet bool
		wantPut bool
	}{
		{name: "read only", mode: cosi.AccessMode_READ_ONLY, wantGet: true},
		{name: "write only", mode: cosi.AccessMode_WRITE_ONLY, wantPut: true},
		{name: "read write", mode: cosi.AccessMode_READ_WRITE, wantGet: true, wantPut: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStaticIAMFixture(t)
			f.createRetainedSource(t)
			f.adopt(t)
			req := grantRequest(tc.mode)
			req.Parameters = f.params
			if _, err := f.server.DriverGrantBucketAccess(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			doc, ok := f.iam.Policy(testUser, cositypes.AccessPolicyName)
			if !ok || strings.Contains(doc, "s3:GetObject") != tc.wantGet || strings.Contains(doc, "s3:PutObject") != tc.wantPut || !strings.Contains(doc, "arn:aws:s3:::"+testBucket) {
				t.Fatalf("unexpected policy for %s: %s", tc.name, doc)
			}
			revoke := revokeRequest()
			revoke.Parameters = f.params
			if _, err := f.server.DriverRevokeBucketAccess(context.Background(), revoke); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestStaticIAMBareWCPRequiresSameNamespace(t *testing.T) {
	for _, tc := range []struct {
		name, sourceNamespace string
		want                  codes.Code
	}{
		{name: "same namespace", sourceNamespace: "consumer", want: codes.OK},
		{name: "different namespace", sourceNamespace: "origin", want: codes.PermissionDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStaticIAMFixture(t)
			ctx := context.Background()
			f.params = map[string]string{"objectStore": "stores/store-a"}
			for _, name := range []string{testBucket, "static-bucket"} {
				bucket, err := f.client.Resource(bucketGVR).Get(ctx, name, metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				if err := unstructured.SetNestedStringMap(bucket.Object, f.params, "spec", "parameters"); err != nil {
					t.Fatal(err)
				}
				if name == testBucket {
					if err := unstructured.SetNestedField(bucket.Object, tc.sourceNamespace, "spec", "bucketClaimRef", "namespace"); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := f.client.Resource(bucketGVR).Update(ctx, bucket, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			_, err := f.server.DriverCreateBucket(ctx, &cosi.DriverCreateBucketRequest{BucketId: testBucket, Parameters: f.params})
			if err != nil {
				t.Fatal(err)
			}
			source, err := f.client.Resource(bucketGVR).Get(ctx, testBucket, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			source.SetAnnotations(map[string]string{"objectstorage.k8.io/bucketclaim-being-deleted": ""})
			if _, err := f.client.Resource(bucketGVR).Update(ctx, source, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			_, err = f.server.DriverGetBucket(ctx, &cosi.DriverGetBucketRequest{BucketId: testBucket, Parameters: f.params})
			wantCode(t, err, tc.want)
			if tc.want != codes.OK {
				if len(f.iam.Users()) != 0 {
					t.Fatal("cross-namespace attempt created IAM users")
				}
				return
			}
			req := grantRequest(cosi.AccessMode_READ_WRITE)
			req.Parameters = f.params
			if _, err := f.server.DriverGrantBucketAccess(ctx, req); err != nil {
				t.Fatalf("same namespace grant: %v", err)
			}
			revoke := revokeRequest()
			revoke.Parameters = f.params
			if _, err := f.server.DriverRevokeBucketAccess(ctx, revoke); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestStaticIAMRejectsReplacedBucketBeforeBackendDeletion(t *testing.T) {
	f := newStaticIAMFixture(t)
	f.createRetainedSource(t)
	f.adopt(t)
	f.markStaticDeleting(t)
	ctx := context.Background()
	bucket, err := f.client.Resource(bucketGVR).Get(ctx, "static-bucket", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	bucket.SetUID("replacement-uid")
	if _, err := f.client.Resource(bucketGVR).Update(ctx, bucket, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	_, err = f.server.DriverDeleteBucket(ctx, &cosi.DriverDeleteBucketRequest{BucketId: testBucket, Parameters: f.params})
	wantCode(t, err, codes.FailedPrecondition)
	if exists, deletes := f.s3.snapshot(testBucket); !exists || deletes != 0 {
		t.Fatalf("replacement caused backend deletion: exists=%v deletes=%d", exists, deletes)
	}
}

func TestStaticIAMLookupFailsClosedOnInvalidOrUnavailableResources(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, f *staticIAMFixture)
		want   codes.Code
	}{
		{name: "bucket list unavailable", want: codes.Unavailable, mutate: func(_ *testing.T, f *staticIAMFixture) {
			f.client.PrependReactor("list", "buckets", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("API unavailable")
			})
		}},
		{name: "static Bucket missing", want: codes.Unavailable, mutate: func(t *testing.T, f *staticIAMFixture) {
			if err := f.client.Resource(bucketGVR).Delete(context.Background(), "static-bucket", metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "static Bucket UID missing", want: codes.FailedPrecondition, mutate: func(t *testing.T, f *staticIAMFixture) {
			mutateIAMBucket(t, f, "static-bucket", func(b *unstructured.Unstructured) { b.SetUID("") })
		}},
		{name: "static Bucket claim missing", want: codes.FailedPrecondition, mutate: func(t *testing.T, f *staticIAMFixture) {
			mutateIAMBucket(t, f, "static-bucket", func(b *unstructured.Unstructured) {
				_ = unstructured.SetNestedField(b.Object, "", "spec", "bucketClaimRef", "name")
			})
		}},
		{name: "consumer policy missing", want: codes.PermissionDenied, mutate: func(t *testing.T, f *staticIAMFixture) {
			if err := f.client.Resource(objectStoreAccessPolicyGVR).Namespace("consumer").Delete(context.Background(), "default", metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "source resource version missing", want: codes.FailedPrecondition, mutate: func(t *testing.T, f *staticIAMFixture) {
			mutateIAMBucket(t, f, testBucket, func(b *unstructured.Unstructured) { b.SetResourceVersion("") })
		}},
		{name: "source is not retained", want: codes.PermissionDenied, mutate: func(t *testing.T, f *staticIAMFixture) {
			mutateIAMBucket(t, f, testBucket, func(b *unstructured.Unstructured) {
				_ = unstructured.SetNestedField(b.Object, "Delete", "spec", "deletionPolicy")
			})
		}},
		{name: "source deletion already reserved", want: codes.FailedPrecondition, mutate: func(t *testing.T, f *staticIAMFixture) {
			mutateIAMBucket(t, f, testBucket, func(b *unstructured.Unstructured) {
				annotations := b.GetAnnotations()
				annotations[staticBindingAnnotation] = "deleting:old/uid"
				b.SetAnnotations(annotations)
			})
		}},
		{name: "source binding malformed", want: codes.FailedPrecondition, mutate: func(t *testing.T, f *staticIAMFixture) {
			mutateIAMBucket(t, f, testBucket, func(b *unstructured.Unstructured) {
				annotations := b.GetAnnotations()
				annotations[staticBindingAnnotation] = "not-a-binding"
				b.SetAnnotations(annotations)
			})
		}},
		{name: "previous static Bucket missing", want: codes.Unavailable, mutate: func(t *testing.T, f *staticIAMFixture) {
			mutateIAMBucket(t, f, testBucket, func(b *unstructured.Unstructured) {
				annotations := b.GetAnnotations()
				annotations[staticBindingAnnotation] = "previous/uid"
				b.SetAnnotations(annotations)
			})
		}},
		{name: "previous static Bucket is not retained", want: codes.FailedPrecondition, mutate: func(t *testing.T, f *staticIAMFixture) {
			createPreviousIAMBinding(t, f, "Delete", false)
		}},
		{name: "previous static claim still exists", want: codes.FailedPrecondition, mutate: func(t *testing.T, f *staticIAMFixture) {
			createPreviousIAMBinding(t, f, "Retain", true)
		}},
		{name: "previous claim lookup unavailable", want: codes.Unavailable, mutate: func(t *testing.T, f *staticIAMFixture) {
			createPreviousIAMBinding(t, f, "Retain", false)
			f.client.PrependReactor("get", "bucketclaims", func(action k8stesting.Action) (bool, runtime.Object, error) {
				if action.(k8stesting.GetAction).GetName() == "previous-claim" {
					return true, nil, errors.New("API unavailable")
				}
				return false, nil, nil
			})
		}},
		{name: "source namespace unavailable", want: codes.Unavailable, mutate: func(t *testing.T, f *staticIAMFixture) {
			gvr := schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
			if err := f.client.Resource(gvr).Delete(context.Background(), "origin", metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "source changes during authorization", want: codes.Unavailable, mutate: func(_ *testing.T, f *staticIAMFixture) {
			reads := 0
			f.client.PrependReactor("get", "buckets", func(action k8stesting.Action) (bool, runtime.Object, error) {
				if action.(k8stesting.GetAction).GetName() != testBucket {
					return false, nil, nil
				}
				reads++
				if reads != 3 {
					return false, nil, nil
				}
				obj, err := f.client.Tracker().Get(bucketGVR, "", testBucket)
				if err != nil {
					return true, nil, err
				}
				changed := obj.(*unstructured.Unstructured).DeepCopy()
				changed.SetResourceVersion("changed")
				return true, changed, nil
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStaticIAMFixture(t)
			f.createRetainedSource(t)
			tc.mutate(t, f)
			_, err := f.server.DriverGetBucket(context.Background(), &cosi.DriverGetBucketRequest{BucketId: testBucket, Parameters: f.params})
			wantCode(t, err, tc.want)
			if exists, deletes := f.s3.snapshot(testBucket); !exists || deletes != 0 || len(f.iam.Calls()) != 0 {
				t.Fatalf("rejected lookup modified backend or IAM: exists=%v deletes=%d", exists, deletes)
			}
		})
	}
}

func createPreviousIAMBinding(t *testing.T, f *staticIAMFixture, deletionPolicy string, claimExists bool) {
	t.Helper()
	ctx := context.Background()
	previous, err := f.client.Resource(bucketGVR).Get(ctx, "static-bucket", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	previous.SetName("previous-static")
	previous.SetUID("previous-uid")
	previous.SetResourceVersion("")
	previous.SetAnnotations(map[string]string{"objectstorage.k8.io/bucketclaim-being-deleted": ""})
	if err := unstructured.SetNestedField(previous.Object, "previous-claim", "spec", "bucketClaimRef", "name"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(previous.Object, deletionPolicy, "spec", "deletionPolicy"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.client.Resource(bucketGVR).Create(ctx, previous, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	mutateIAMBucket(t, f, testBucket, func(bucket *unstructured.Unstructured) {
		annotations := bucket.GetAnnotations()
		annotations[staticBindingAnnotation] = "previous-static/previous-uid"
		bucket.SetAnnotations(annotations)
	})
	if claimExists {
		gvr := schema.GroupVersionResource{Group: "objectstorage.k8s.io", Version: "v1alpha2", Resource: "bucketclaims"}
		claim := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "objectstorage.k8s.io/v1alpha2", "kind": "BucketClaim",
			"metadata": map[string]interface{}{"name": "previous-claim", "namespace": "consumer"},
		}}
		if _, err := f.client.Resource(gvr).Namespace("consumer").Create(ctx, claim, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
}

func mutateIAMBucket(t *testing.T, f *staticIAMFixture, name string, mutate func(*unstructured.Unstructured)) {
	t.Helper()
	ctx := context.Background()
	bucket, err := f.client.Resource(bucketGVR).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	mutate(bucket)
	if _, err := f.client.Resource(bucketGVR).Update(ctx, bucket, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestStaticIAMGrantFailsClosedWhenIdentityCannotBeRead(t *testing.T) {
	accessGVR := schema.GroupVersionResource{Group: "objectstorage.k8s.io", Version: "v1alpha2", Resource: "bucketaccesses"}
	claimGVR := schema.GroupVersionResource{Group: "objectstorage.k8s.io", Version: "v1alpha2", Resource: "bucketclaims"}
	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, f *staticIAMFixture)
		want   codes.Code
	}{
		{name: "access list unavailable", want: codes.Unavailable, mutate: func(_ *testing.T, f *staticIAMFixture) {
			f.client.PrependReactor("list", "bucketaccesses", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("API unavailable") })
		}},
		{name: "access missing", want: codes.Unavailable, mutate: func(t *testing.T, f *staticIAMFixture) {
			if err := f.client.Resource(accessGVR).Namespace("consumer").Delete(context.Background(), "access", metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "access deleting", want: codes.FailedPrecondition, mutate: func(t *testing.T, f *staticIAMFixture) {
			mutateIAMNamespaced(t, f, accessGVR, "consumer", "access", func(obj *unstructured.Unstructured) {
				_ = unstructured.SetNestedField(obj.Object, "2026-01-01T00:00:00Z", "metadata", "deletionTimestamp")
			})
		}},
		{name: "accessed buckets missing", want: codes.FailedPrecondition, mutate: func(t *testing.T, f *staticIAMFixture) {
			mutateIAMNamespaced(t, f, accessGVR, "consumer", "access", func(obj *unstructured.Unstructured) {
				unstructured.RemoveNestedField(obj.Object, "status", "accessedBuckets")
			})
		}},
		{name: "claim references missing", want: codes.FailedPrecondition, mutate: func(t *testing.T, f *staticIAMFixture) {
			mutateIAMNamespaced(t, f, accessGVR, "consumer", "access", func(obj *unstructured.Unstructured) {
				unstructured.RemoveNestedField(obj.Object, "spec", "bucketClaims")
			})
		}},
		{name: "claim missing", want: codes.Unavailable, mutate: func(t *testing.T, f *staticIAMFixture) {
			if err := f.client.Resource(claimGVR).Namespace("consumer").Delete(context.Background(), "static-claim", metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "bound Bucket missing", want: codes.Unavailable, mutate: func(t *testing.T, f *staticIAMFixture) {
			if err := f.client.Resource(bucketGVR).Delete(context.Background(), "static-bucket", metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "retained binding read fails", want: codes.Unavailable, mutate: func(_ *testing.T, f *staticIAMFixture) {
			reads := 0
			f.client.PrependReactor("get", "buckets", func(action k8stesting.Action) (bool, runtime.Object, error) {
				if action.(k8stesting.GetAction).GetName() == testBucket {
					reads++
					if reads == 2 {
						return true, nil, errors.New("API unavailable")
					}
				}
				return false, nil, nil
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStaticIAMFixture(t)
			f.createRetainedSource(t)
			f.adopt(t)
			tc.mutate(t, f)
			req := grantRequest(cosi.AccessMode_READ_WRITE)
			req.Parameters = f.params
			_, err := f.server.DriverGrantBucketAccess(context.Background(), req)
			wantCode(t, err, tc.want)
			if len(f.iam.Calls()) != 0 || len(f.iam.Users()) != 0 || len(f.creds.data) != 0 {
				t.Fatal("grant reached IAM or created credentials despite failed authorization")
			}
		})
	}
}

func mutateIAMNamespaced(t *testing.T, f *staticIAMFixture, gvr schema.GroupVersionResource, namespace, name string, mutate func(*unstructured.Unstructured)) {
	t.Helper()
	ctx := context.Background()
	obj, err := f.client.Resource(gvr).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	mutate(obj)
	if _, err := f.client.Resource(gvr).Namespace(namespace).Update(ctx, obj, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestStaticIAMDeletionFailsClosedOnIdentityAndAPIErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, f *staticIAMFixture)
		want   codes.Code
	}{
		{name: "source ID changed", want: codes.FailedPrecondition, mutate: func(t *testing.T, f *staticIAMFixture) {
			mutateIAMBucket(t, f, testBucket, func(b *unstructured.Unstructured) {
				_ = unstructured.SetNestedField(b.Object, "bc-other", "status", "bucketID")
			})
		}},
		{name: "source has no binding and is not deleting", want: codes.FailedPrecondition, mutate: func(t *testing.T, f *staticIAMFixture) {
			mutateIAMBucket(t, f, testBucket, func(b *unstructured.Unstructured) {
				annotations := b.GetAnnotations()
				delete(annotations, staticBindingAnnotation)
				b.SetAnnotations(annotations)
			})
		}},
		{name: "source binding malformed", want: codes.FailedPrecondition, mutate: func(t *testing.T, f *staticIAMFixture) {
			mutateIAMBucket(t, f, testBucket, func(b *unstructured.Unstructured) {
				annotations := b.GetAnnotations()
				annotations[staticBindingAnnotation] = "bad-binding"
				b.SetAnnotations(annotations)
			})
		}},
		{name: "bound static Bucket unavailable", want: codes.Unavailable, mutate: func(_ *testing.T, f *staticIAMFixture) {
			f.client.PrependReactor("get", "buckets", func(action k8stesting.Action) (bool, runtime.Object, error) {
				if action.(k8stesting.GetAction).GetName() == "static-bucket" {
					return true, nil, errors.New("API unavailable")
				}
				return false, nil, nil
			})
		}},
		{name: "source resource version missing", want: codes.FailedPrecondition, mutate: func(t *testing.T, f *staticIAMFixture) {
			mutateIAMBucket(t, f, testBucket, func(b *unstructured.Unstructured) { b.SetResourceVersion("") })
		}},
		{name: "deletion reservation conflicts", want: codes.Unavailable, mutate: func(_ *testing.T, f *staticIAMFixture) {
			f.client.PrependReactor("update", "buckets", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("resource version conflict")
			})
		}},
		{name: "successor missing before delete reservation", want: codes.FailedPrecondition, mutate: func(t *testing.T, f *staticIAMFixture) {
			if err := f.client.Resource(bucketGVR).Delete(context.Background(), "static-bucket", metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStaticIAMFixture(t)
			f.createRetainedSource(t)
			f.adopt(t)
			f.markStaticDeleting(t)
			tc.mutate(t, f)
			_, err := f.server.DriverDeleteBucket(context.Background(), &cosi.DriverDeleteBucketRequest{BucketId: testBucket, Parameters: f.params})
			wantCode(t, err, tc.want)
			if exists, deletes := f.s3.snapshot(testBucket); !exists || deletes != 0 || len(f.iam.Calls()) != 0 {
				t.Fatalf("rejected deletion touched backend: exists=%v deletes=%d", exists, deletes)
			}
		})
	}
}

type legacyOnlyAuthorizer struct{}

func (legacyOnlyAuthorizer) Authorize(context.Context, string, map[string]string) error { return nil }

func TestStaticIAMFailsClosedWithoutIdentityAuthorizer(t *testing.T) {
	for _, tc := range []struct {
		name       string
		authorizer BucketClaimAuthorizer
	}{
		{name: "nil authorizer"},
		{name: "legacy-only authorizer", authorizer: legacyOnlyAuthorizer{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStaticIAMFixture(t)
			f.createRetainedSource(t)
			f.adopt(t)
			f.server.authorizer = tc.authorizer
			ctx := context.Background()
			_, err := f.server.DriverGetBucket(ctx, &cosi.DriverGetBucketRequest{BucketId: testBucket, Parameters: f.params})
			wantCode(t, err, codes.FailedPrecondition)
			req := grantRequest(cosi.AccessMode_READ_WRITE)
			req.Parameters = f.params
			_, err = f.server.DriverGrantBucketAccess(ctx, req)
			wantCode(t, err, codes.FailedPrecondition)
			_, err = f.server.DriverDeleteBucket(ctx, &cosi.DriverDeleteBucketRequest{BucketId: testBucket, Parameters: f.params})
			wantCode(t, err, codes.FailedPrecondition)
			if exists, deletes := f.s3.snapshot(testBucket); !exists || deletes != 0 || len(f.iam.Calls()) != 0 {
				t.Fatalf("missing authorizer touched backend: exists=%v deletes=%d", exists, deletes)
			}
		})
	}
}
