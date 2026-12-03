//go:build integration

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
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/backend"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/policy"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/store"
	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
)

const endpointVariable = "MINIO_IAM_SHIM_TEST_ENDPOINT"

// minioFixture runs the shim against a real MinIO and reaches both through the driver's
// backend client: IAM calls go to the shim, S3 calls go to MinIO.
type minioFixture struct {
	endpoint string
	backend  backend.ObjectStoreBackend
	granted  string
	other    string
}

// newMinioFixture starts the shim against the MinIO named by MINIO_IAM_SHIM_TEST_ENDPOINT and
// creates two empty buckets, both removed when the test ends.
func newMinioFixture(t *testing.T) *minioFixture {
	t.Helper()
	endpoint := os.Getenv(endpointVariable)
	if endpoint == "" {
		t.Fatalf("%s is not set; run make test-minio-iam-shim-integration", endpointVariable)
	}
	admin, err := newAdmin(endpoint, rootUser, rootSecret)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(newShim(admin, rootUser))
	t.Cleanup(server.Close)

	be, err := backend.NewObjectStoreBackend(&store.ServiceConfig{
		AccessKey:   rootUser,
		SecretKey:   rootSecret,
		IAMEndpoint: server.URL,
		S3Endpoint:  endpoint,
		Region:      cositypes.DefaultRegion,
	})
	if err != nil {
		t.Fatal(err)
	}
	f := &minioFixture{endpoint: endpoint, backend: be, granted: randomBucket(), other: randomBucket()}
	for _, bucket := range []string{f.granted, f.other} {
		if err := be.CreateBucket(context.Background(), bucket); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.removeBucket(t, bucket) })
	}
	return f
}

// s3As returns an S3 client of MinIO that signs with the given key.
func (f *minioFixture) s3As(accessKey, secretKey string) *s3.Client {
	return s3.NewFromConfig(aws.Config{
		Region:      cositypes.DefaultRegion,
		Credentials: credentials.NewStaticCredentialsProvider(accessKey, secretKey, ""),
	}, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(f.endpoint)
		o.UsePathStyle = true
	})
}

// removeBucket deletes a bucket and its objects as the root user.
func (f *minioFixture) removeBucket(t *testing.T, bucket string) {
	ctx := context.Background()
	root := f.s3As(rootUser, rootSecret)
	objects, err := root.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket)})
	if err != nil {
		t.Errorf("list %s: %v", bucket, err)
		return
	}
	for _, object := range objects.Contents {
		if _, err := root.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: object.Key}); err != nil {
			t.Errorf("delete %s/%s: %v", bucket, aws.ToString(object.Key), err)
		}
	}
	if err := f.backend.DeleteBucket(ctx, bucket); err != nil {
		t.Errorf("delete bucket %s: %v", bucket, err)
	}
}

func randomBucket() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return cositypes.BucketPrefix + "iam-shim-" + hex.EncodeToString(b)
}

func put(ctx context.Context, client *s3.Client, bucket string) error {
	_, err := client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(bucket), Key: aws.String("object"), Body: strings.NewReader("data"),
	})
	return err
}

func get(ctx context.Context, client *s3.Client, bucket string) error {
	out, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String("object")})
	if err != nil {
		return err
	}
	_, err = io.Copy(io.Discard, out.Body)
	out.Body.Close()
	return err
}

// grant builds the driver's policy document for objectData access to one bucket.
func grant(t *testing.T, bucket string, mode policy.Mode) string {
	t.Helper()
	document, err := policy.Build([]policy.BucketAccess{{Bucket: bucket, ObjectData: mode}})
	if err != nil {
		t.Fatal(err)
	}
	return document
}

// removeUser revokes a user the way the driver does, ignoring what is already gone, so a
// failed test leaves nothing behind in MinIO.
func removeUser(t *testing.T, be backend.ObjectStoreBackend, user string) {
	ctx := context.Background()
	keys, err := be.ListAccessKeys(ctx, user)
	if errors.Is(err, backend.ErrNotFound) {
		return
	}
	for _, key := range keys {
		_ = be.DeleteAccessKey(ctx, user, key)
	}
	_ = be.DeleteUserPolicy(ctx, user, cositypes.AccessPolicyName)
	if err := be.DeleteUser(ctx, user); err != nil && !errors.Is(err, backend.ErrNotFound) {
		t.Errorf("remove user %s: %v", user, err)
	}
}

// TestIntegrationAccessFollowsUserPolicy checks the MinIO behaviour the shim maps IAM onto: a
// service account is limited to its parent's policy, follows changes to it, and stops
// working once deleted.
func TestIntegrationAccessFollowsUserPolicy(t *testing.T) {
	ctx := context.Background()
	f := newMinioFixture(t)
	user := cositypes.UserPrefix + strings.TrimPrefix(f.granted, cositypes.BucketPrefix)

	// Setup: a user with read-write object access to one bucket, and one key.
	if err := f.backend.CreateUser(ctx, user); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	t.Cleanup(func() { removeUser(t, f.backend, user) })
	if err := f.backend.PutUserPolicy(ctx, user, cositypes.AccessPolicyName, grant(t, f.granted, policy.ReadWrite)); err != nil {
		t.Fatalf("PutUserPolicy: %v", err)
	}
	credential, err := f.backend.CreateAccessKey(ctx, user)
	if err != nil {
		t.Fatalf("CreateAccessKey: %v", err)
	}
	client := f.s3As(credential.AccessKeyID, credential.SecretKey)

	// The key works on the granted bucket only.
	if err := f.backend.Probe(ctx, credential, f.granted); err != nil {
		t.Fatalf("driver probe of the granted bucket: %v", err)
	}
	if err := put(ctx, client, f.granted); err != nil {
		t.Fatalf("write to the granted bucket: %v", err)
	}
	if err := put(ctx, client, f.other); apiCode(err) != "AccessDenied" {
		t.Fatalf("write to another bucket: error %v, want AccessDenied", err)
	}

	// Narrowing the user's policy narrows the existing key.
	if err := f.backend.PutUserPolicy(ctx, user, cositypes.AccessPolicyName, grant(t, f.granted, policy.ReadOnly)); err != nil {
		t.Fatalf("PutUserPolicy read-only: %v", err)
	}
	if err := put(ctx, client, f.granted); apiCode(err) != "AccessDenied" {
		t.Fatalf("write after the policy became read-only: error %v, want AccessDenied", err)
	}
	if err := get(ctx, client, f.granted); err != nil {
		t.Fatalf("read after the policy became read-only: %v", err)
	}

	// Removing the user's policy removes the key's access.
	if err := f.backend.DeleteUserPolicy(ctx, user, cositypes.AccessPolicyName); err != nil {
		t.Fatalf("DeleteUserPolicy: %v", err)
	}
	if err := get(ctx, client, f.granted); apiCode(err) != "AccessDenied" {
		t.Fatalf("read after DeleteUserPolicy: error %v, want AccessDenied", err)
	}

	// A deleted key is unknown to MinIO.
	if err := f.backend.DeleteAccessKey(ctx, user, credential.AccessKeyID); err != nil {
		t.Fatalf("DeleteAccessKey: %v", err)
	}
	if err := f.backend.Probe(ctx, credential, f.granted); !errors.Is(err, backend.ErrBadCredentials) {
		t.Fatalf("driver probe with a deleted key: error %v, want ErrBadCredentials", err)
	}
	if err := f.backend.DeleteAccessKey(ctx, user, credential.AccessKeyID); !errors.Is(err, backend.ErrNotFound) {
		t.Fatalf("second DeleteAccessKey: error %v, want ErrNotFound", err)
	}
	if err := f.backend.DeleteUser(ctx, user); err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}
}

// TestIntegrationRejectsMalformedPolicy checks that MinIO's rejection of a policy that is not
// valid reaches the caller as IAM's MalformedPolicyDocument.
func TestIntegrationRejectsMalformedPolicy(t *testing.T) {
	ctx := context.Background()
	f := newMinioFixture(t)
	user := cositypes.UserPrefix + strings.TrimPrefix(f.granted, cositypes.BucketPrefix)
	if err := f.backend.CreateUser(ctx, user); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	t.Cleanup(func() { removeUser(t, f.backend, user) })

	err := f.backend.PutUserPolicy(ctx, user, cositypes.AccessPolicyName,
		`{"Version":"2012-10-17","Statement":[{"Effect":"Maybe","Action":["s3:GetObject"],"Resource":"arn:aws:s3:::`+f.granted+`/*"}]}`)

	if code := apiCode(err); code != "MalformedPolicyDocument" {
		t.Fatalf("error code = %q (%v), want MalformedPolicyDocument", code, err)
	}
}
