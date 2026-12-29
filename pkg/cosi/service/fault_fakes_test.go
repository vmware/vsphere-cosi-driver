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
	"errors"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	cosi "sigs.k8s.io/container-object-storage-interface/proto"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/backend"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/store"
)

// errInjected is the failure a test puts into one dependency call.
var errInjected = errors.New("injected failure")

// faultyBackend wraps the in-memory fakeBackend. A method with an entry in faults returns
// that error without reaching the fake, so a test can break one backend call at a time.
type faultyBackend struct {
	*fakeBackend
	faults map[string]error
	// onProbe, when set, runs at the start of every Probe.
	onProbe func()
}

func (b *faultyBackend) CreateBucket(ctx context.Context, bucket string, opts backend.BucketOptions) error {
	if err := b.faults["CreateBucket"]; err != nil {
		return err
	}
	return b.fakeBackend.CreateBucket(ctx, bucket, opts)
}

func (b *faultyBackend) DeleteBucket(ctx context.Context, bucket string) error {
	if err := b.faults["DeleteBucket"]; err != nil {
		return err
	}
	return b.fakeBackend.DeleteBucket(ctx, bucket)
}

func (b *faultyBackend) BucketExists(ctx context.Context, bucket string) (bool, error) {
	if err := b.faults["BucketExists"]; err != nil {
		return false, err
	}
	return b.fakeBackend.BucketExists(ctx, bucket)
}

func (b *faultyBackend) CreateUser(ctx context.Context, user string) error {
	if err := b.faults["CreateUser"]; err != nil {
		return err
	}
	return b.fakeBackend.CreateUser(ctx, user)
}

func (b *faultyBackend) DeleteUser(ctx context.Context, user string) error {
	if err := b.faults["DeleteUser"]; err != nil {
		return err
	}
	return b.fakeBackend.DeleteUser(ctx, user)
}

func (b *faultyBackend) GetUserPolicy(ctx context.Context, user, policyName string) (string, error) {
	if err := b.faults["GetUserPolicy"]; err != nil {
		return "", err
	}
	return b.fakeBackend.GetUserPolicy(ctx, user, policyName)
}

func (b *faultyBackend) PutUserPolicy(ctx context.Context, user, policyName, document string) error {
	if err := b.faults["PutUserPolicy"]; err != nil {
		return err
	}
	return b.fakeBackend.PutUserPolicy(ctx, user, policyName, document)
}

func (b *faultyBackend) DeleteUserPolicy(ctx context.Context, user, policyName string) error {
	if err := b.faults["DeleteUserPolicy"]; err != nil {
		return err
	}
	return b.fakeBackend.DeleteUserPolicy(ctx, user, policyName)
}

func (b *faultyBackend) ListAccessKeys(ctx context.Context, user string) ([]string, error) {
	if err := b.faults["ListAccessKeys"]; err != nil {
		return nil, err
	}
	return b.fakeBackend.ListAccessKeys(ctx, user)
}

func (b *faultyBackend) CreateAccessKey(ctx context.Context, user string) (store.Credential, error) {
	if err := b.faults["CreateAccessKey"]; err != nil {
		return store.Credential{}, err
	}
	return b.fakeBackend.CreateAccessKey(ctx, user)
}

func (b *faultyBackend) DeleteAccessKey(ctx context.Context, user, accessKeyID string) error {
	if err := b.faults["DeleteAccessKey"]; err != nil {
		return err
	}
	return b.fakeBackend.DeleteAccessKey(ctx, user, accessKeyID)
}

func (b *faultyBackend) Probe(ctx context.Context, credential store.Credential, bucket string) error {
	if b.onProbe != nil {
		b.onProbe()
	}
	if err := b.faults["Probe"]; err != nil {
		return err
	}
	return b.fakeBackend.Probe(ctx, credential, bucket)
}

// faultyCreds wraps the in-memory fakeCreds. Get and Delete fail with their configured
// error. Put still uses fakeCreds.putErr.
type faultyCreds struct {
	*fakeCreds
	getErr    error
	deleteErr error
}

func (c *faultyCreds) Get(ctx context.Context, user string) (*store.Credential, error) {
	if c.getErr != nil {
		return nil, c.getErr
	}
	return c.fakeCreds.Get(ctx, user)
}

func (c *faultyCreds) Delete(ctx context.Context, user string) error {
	if c.deleteErr != nil {
		return c.deleteErr
	}
	return c.fakeCreds.Delete(ctx, user)
}

// faultFixture is newFixture with the backend and the credential store wrapped. The
// embedded fixture keeps the in-memory state (be, creds), and fb and fc inject faults.
// fixture.creds is the store the server reads through fc.
type faultFixture struct {
	*fixture
	fb *faultyBackend
	fc *faultyCreds
}

func newFaultFixture() *faultFixture {
	f := newFixture()
	fb := &faultyBackend{fakeBackend: f.be, faults: map[string]error{}}
	fc := &faultyCreds{fakeCreds: f.creds}
	f.prov.backend = fb
	f.srv.creds = fc
	return &faultFixture{fixture: f, fb: fb, fc: fc}
}

// logTo sends the driver's log to an observer at level and returns what it records.
func (ff *faultFixture) logTo(level zapcore.LevelEnabler) *observer.ObservedLogs {
	core, logs := observer.New(level)
	ff.srv.log = zap.New(core).Sugar()
	return logs
}

// grantKeyID runs a grant that must succeed and returns the access key ID it handed back.
func (ff *faultFixture) grantKeyID(t *testing.T, req *cosi.DriverGrantBucketAccessRequest) string {
	t.Helper()
	resp, err := ff.srv.DriverGrantBucketAccess(context.Background(), req)
	if err != nil {
		t.Fatalf("grant: %v", err)
	}
	return resp.GetCredentials().GetS3().GetAccessKeyId()
}
