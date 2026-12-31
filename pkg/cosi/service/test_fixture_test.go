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
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/backend"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/store"
)

const (
	testUser    = "ba-0a1b2c3d-4e5f-6071-8293-a4b5c6d7e8f9"
	testBucket  = "bc-11111111-2222-3333-4444-555555555555"
	testBucket2 = "bc-66666666-7777-8888-9999-000000000000"
)

func testBucketParameters() map[string]string {
	return map[string]string{
		"objectStore": "team-a/store-a",
	}
}

func testAccessParameters() map[string]string {
	return map[string]string{"objectStore": "team-a/store-a"}
}

// fakeBackend is an in-memory ObjectStore. calls records every mutating call in order.
type fakeBackend struct {
	calls    []string
	buckets  map[string]bool
	nonEmpty map[string]bool
	taken    map[string]bool
	users    map[string]*fakeUser
	keySeq   int

	// probeBad is how many probes fail with ErrBadCredentials before the key is accepted.
	probeBad int
	// probeErr, when set, is returned by every probe.
	probeErr   error
	probes     int
	policyGets int
}

type fakeUser struct {
	policy string
	keys   map[string]string
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{
		buckets:  map[string]bool{testBucket: true},
		nonEmpty: map[string]bool{},
		taken:    map[string]bool{},
		users:    map[string]*fakeUser{},
	}
}

func (f *fakeBackend) record(format string, args ...any) {
	f.calls = append(f.calls, fmt.Sprintf(format, args...))
}

func (f *fakeBackend) count(prefix string) int {
	n := 0
	for _, call := range f.calls {
		if strings.HasPrefix(call, prefix) {
			n++
		}
	}
	return n
}

func (f *fakeBackend) S3Endpoint() string { return "https://s3.example" }
func (f *fakeBackend) Region() string     { return "us-east-1" }

func (f *fakeBackend) CreateBucket(_ context.Context, bucket string) error {
	f.record("CreateBucket %s", bucket)
	if f.taken[bucket] {
		return backend.ErrBucketTaken
	}
	f.buckets[bucket] = true
	return nil
}

func (f *fakeBackend) DeleteBucket(_ context.Context, bucket string) error {
	f.record("DeleteBucket %s", bucket)
	if !f.buckets[bucket] {
		return backend.ErrNotFound
	}
	if f.nonEmpty[bucket] {
		return backend.ErrBucketNotEmpty
	}
	delete(f.buckets, bucket)
	return nil
}

func (f *fakeBackend) BucketExists(_ context.Context, bucket string) (bool, error) {
	return f.buckets[bucket], nil
}

func (f *fakeBackend) CreateUser(_ context.Context, user string) error {
	f.record("CreateUser %s", user)
	if f.users[user] != nil {
		return backend.ErrAlreadyExists
	}
	f.users[user] = &fakeUser{keys: map[string]string{}}
	return nil
}

func (f *fakeBackend) DeleteUser(_ context.Context, user string) error {
	f.record("DeleteUser %s", user)
	if f.users[user] == nil {
		return backend.ErrNotFound
	}
	delete(f.users, user)
	return nil
}

func (f *fakeBackend) GetUserPolicy(_ context.Context, user, _ string) (string, error) {
	f.policyGets++
	if f.users[user] == nil || f.users[user].policy == "" {
		return "", backend.ErrNotFound
	}
	return f.users[user].policy, nil
}

func (f *fakeBackend) PutUserPolicy(_ context.Context, user, _, document string) error {
	f.record("PutUserPolicy %s", user)
	if f.users[user] == nil {
		return backend.ErrNotFound
	}
	f.users[user].policy = document
	return nil
}

func (f *fakeBackend) DeleteUserPolicy(_ context.Context, user, _ string) error {
	f.record("DeleteUserPolicy %s", user)
	if f.users[user] == nil {
		return backend.ErrNotFound
	}
	f.users[user].policy = ""
	return nil
}

func (f *fakeBackend) ListAccessKeys(_ context.Context, user string) ([]string, error) {
	if f.users[user] == nil {
		return nil, backend.ErrNotFound
	}
	var ids []string
	for id := range f.users[user].keys {
		ids = append(ids, id)
	}
	return ids, nil
}

func (f *fakeBackend) CreateAccessKey(_ context.Context, user string) (store.Credential, error) {
	f.record("CreateAccessKey %s", user)
	if f.users[user] == nil {
		return store.Credential{}, backend.ErrNotFound
	}
	f.keySeq++
	credential := store.Credential{
		AccessKeyID: fmt.Sprintf("AKIA%04d", f.keySeq),
		SecretKey:   fmt.Sprintf("secret-%04d", f.keySeq),
	}
	f.users[user].keys[credential.AccessKeyID] = credential.SecretKey
	return credential, nil
}

func (f *fakeBackend) DeleteAccessKey(_ context.Context, user, id string) error {
	f.record("DeleteAccessKey %s %s", user, id)
	if f.users[user] == nil || f.users[user].keys[id] == "" {
		return backend.ErrNotFound
	}
	delete(f.users[user].keys, id)
	return nil
}

func (f *fakeBackend) Probe(_ context.Context, credential store.Credential, _ string) error {
	f.probes++
	if f.probeErr != nil {
		return f.probeErr
	}
	if f.probeBad > 0 {
		f.probeBad--
		return backend.ErrBadCredentials
	}
	for _, user := range f.users {
		if user.keys[credential.AccessKeyID] == credential.SecretKey {
			return nil
		}
	}
	return backend.ErrBadCredentials
}

type fakeProvider struct {
	backend backend.ObjectStoreBackend
	err     error
}

func (p *fakeProvider) ForObjectStore(context.Context, map[string]string) (backend.ObjectStoreBackend, error) {
	return p.backend, p.err
}

type fakeCreds struct {
	data   map[string]store.Credential
	putErr error
}

func (c *fakeCreds) Get(_ context.Context, user string) (*store.Credential, error) {
	credential, ok := c.data[user]
	if !ok {
		return nil, fmt.Errorf("credential for %q: %w", user, store.ErrNotFound)
	}
	return &credential, nil
}

func (c *fakeCreds) Put(_ context.Context, user string, credential store.Credential) error {
	if c.putErr != nil {
		return c.putErr
	}
	c.data[user] = credential
	return nil
}

func (c *fakeCreds) Delete(_ context.Context, user string) error {
	delete(c.data, user)
	return nil
}

type fixture struct {
	be    *fakeBackend
	creds *fakeCreds
	prov  *fakeProvider
	srv   *ProvisionerServer
}

type allowTestBucketAuthorizer struct{}

func (allowTestBucketAuthorizer) Authorize(context.Context, string, map[string]string) error {
	return nil
}

func (allowTestBucketAuthorizer) AuthorizeStaticLookup(context.Context, string, map[string]string) error {
	return nil
}

func (allowTestBucketAuthorizer) AuthorizeGrant(context.Context, string, []string, map[string]string) error {
	return nil
}

func (allowTestBucketAuthorizer) AuthorizeDelete(context.Context, string, map[string]string) (bool, error) {
	return false, nil
}

func newFixture() *fixture {
	be := newFakeBackend()
	creds := &fakeCreds{data: map[string]store.Credential{}}
	prov := &fakeProvider{backend: be}
	srv := NewProvisionerServer(zap.NewNop().Sugar(), prov, creds,
		WithProbeTimeout(50*time.Millisecond), WithProbeInterval(time.Millisecond),
		WithBucketClaimAuthorizer(allowTestBucketAuthorizer{}))
	return &fixture{be: be, creds: creds, prov: prov, srv: srv}
}

func wantCode(t *testing.T, err error, want codes.Code) {
	t.Helper()
	if got := status.Code(err); got != want {
		t.Fatalf("code = %v (%v), want %v", got, err, want)
	}
}
