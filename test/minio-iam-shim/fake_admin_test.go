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
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/minio/madmin-go/v3"
)

// MinIO admin error codes only the fake returns, as the pinned MinIO release returns them.
const (
	minioNoSuchPolicy         = "XMinioAdminNoSuchPolicy"
	minioPolicyAlreadyApplied = "XMinioAdminPolicyChangeAlreadyApplied"
	minioPolicyInUse          = "XMinioIAMPolicyInUse"
)

// fakeAdmin is an in-memory MinIO admin API. It keeps the MinIO behaviour the shim relies
// on: AddUser overwrites an existing user, RemoveUser also removes the user's service
// accounts, an attached policy cannot be removed, and failures carry MinIO's admin error
// codes.
type fakeAdmin struct {
	mu       sync.Mutex
	users    map[string]*fakeUser
	policies map[string][]byte
	accounts map[string]string // service account access key -> parent user
	issued   int

	// afterGetUserInfo, when set, runs once GetUserInfo has read its answer, before it
	// returns it.
	afterGetUserInfo func()
}

// fakeUser is one MinIO user: its secret and the policies attached to it.
type fakeUser struct {
	secret   string
	policies []string
}

func newFakeAdmin() *fakeAdmin {
	return &fakeAdmin{
		users:    map[string]*fakeUser{},
		policies: map[string][]byte{},
		accounts: map[string]string{},
	}
}

func minioError(code, format string, args ...any) error {
	return madmin.ErrorResponse{Code: code, Message: fmt.Sprintf(format, args...)}
}

func (f *fakeAdmin) AddUser(_ context.Context, accessKey, secretKey string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if user, ok := f.users[accessKey]; ok {
		user.secret = secretKey
		return nil
	}
	f.users[accessKey] = &fakeUser{secret: secretKey}
	return nil
}

func (f *fakeAdmin) RemoveUser(_ context.Context, accessKey string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.users[accessKey]; !ok {
		return minioError(minioNoSuchUser, "The specified user does not exist.")
	}
	delete(f.users, accessKey)
	for key, parent := range f.accounts {
		if parent == accessKey {
			delete(f.accounts, key)
		}
	}
	return nil
}

func (f *fakeAdmin) GetUserInfo(_ context.Context, name string) (madmin.UserInfo, error) {
	info, err := f.readUserInfo(name)
	if f.afterGetUserInfo != nil {
		f.afterGetUserInfo()
	}
	return info, err
}

func (f *fakeAdmin) readUserInfo(name string) (madmin.UserInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	user, ok := f.users[name]
	if !ok {
		return madmin.UserInfo{}, minioError(minioNoSuchUser, "The specified user does not exist.")
	}
	return madmin.UserInfo{
		SecretKey:  user.secret,
		PolicyName: strings.Join(user.policies, ","),
		Status:     madmin.AccountEnabled,
	}, nil
}

func (f *fakeAdmin) AddCannedPolicy(_ context.Context, policyName string, policy []byte) error {
	// MinIO parses the document before it checks the version.
	var document struct {
		Version   string
		Statement []struct{ Effect string }
	}
	if err := json.Unmarshal(policy, &document); err != nil {
		return minioError(minioMalformedIAMPolicy, "%v", err)
	}
	for _, statement := range document.Statement {
		if statement.Effect != "Allow" && statement.Effect != "Deny" {
			return minioError(minioMalformedIAMPolicy, "invalid Effect %q", statement.Effect)
		}
	}
	if document.Version == "" {
		return minioError(minioMalformedPolicy, "The policy must contain a valid version string")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.policies[policyName] = slices.Clone(policy)
	return nil
}

func (f *fakeAdmin) RemoveCannedPolicy(_ context.Context, policyName string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.policies[policyName]; !ok {
		return minioError(minioNoSuchPolicy, "The canned policy does not exist.")
	}
	for _, user := range f.users {
		if slices.Contains(user.policies, policyName) {
			return minioError(minioPolicyInUse, "The policy is attached and cannot be removed.")
		}
	}
	delete(f.policies, policyName)
	return nil
}

func (f *fakeAdmin) AttachPolicy(_ context.Context, r madmin.PolicyAssociationReq) (madmin.PolicyAssociationResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	user, ok := f.users[r.User]
	if !ok {
		return madmin.PolicyAssociationResp{}, minioError(minioNoSuchUser, "The specified user does not exist.")
	}
	for _, name := range r.Policies {
		if _, ok := f.policies[name]; !ok {
			return madmin.PolicyAssociationResp{}, minioError(minioNoSuchPolicy, "The canned policy does not exist.")
		}
		if slices.Contains(user.policies, name) {
			return madmin.PolicyAssociationResp{}, minioError(minioPolicyAlreadyApplied, "The specified policy change is already in effect.")
		}
	}
	user.policies = append(user.policies, r.Policies...)
	return madmin.PolicyAssociationResp{PoliciesAttached: r.Policies}, nil
}

func (f *fakeAdmin) DetachPolicy(_ context.Context, r madmin.PolicyAssociationReq) (madmin.PolicyAssociationResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	user, ok := f.users[r.User]
	if !ok {
		return madmin.PolicyAssociationResp{}, minioError(minioNoSuchUser, "The specified user does not exist.")
	}
	for _, name := range r.Policies {
		if !slices.Contains(user.policies, name) {
			return madmin.PolicyAssociationResp{}, minioError(minioPolicyAlreadyApplied, "The specified policy change is already in effect.")
		}
	}
	user.policies = slices.DeleteFunc(user.policies, func(name string) bool {
		return slices.Contains(r.Policies, name)
	})
	return madmin.PolicyAssociationResp{PoliciesDetached: r.Policies}, nil
}

func (f *fakeAdmin) AddServiceAccount(_ context.Context, opts madmin.AddServiceAccountReq) (madmin.Credentials, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.users[opts.TargetUser]; !ok {
		return madmin.Credentials{}, minioError(minioNoSuchUser, "The specified user does not exist.")
	}
	f.issued++
	accessKey := fmt.Sprintf("SVCACCT%013d", f.issued)
	f.accounts[accessKey] = opts.TargetUser
	return madmin.Credentials{AccessKey: accessKey, SecretKey: "secret-" + accessKey}, nil
}

func (f *fakeAdmin) ListServiceAccounts(_ context.Context, user string) (madmin.ListServiceAccountsResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var resp madmin.ListServiceAccountsResp
	for _, key := range f.accessKeysLocked(user) {
		resp.Accounts = append(resp.Accounts, madmin.ServiceAccountInfo{
			ParentUser: user, AccountStatus: "on", ImpliedPolicy: true, AccessKey: key,
		})
	}
	return resp, nil
}

func (f *fakeAdmin) InfoServiceAccount(_ context.Context, accessKey string) (madmin.InfoServiceAccountResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	parent, ok := f.accounts[accessKey]
	if !ok {
		return madmin.InfoServiceAccountResp{}, minioError(minioNoSuchServiceAccount, "The specified service account is not found")
	}
	return madmin.InfoServiceAccountResp{ParentUser: parent, AccountStatus: "on", ImpliedPolicy: true}, nil
}

func (f *fakeAdmin) DeleteServiceAccount(_ context.Context, serviceAccount string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.accounts[serviceAccount]; !ok {
		return minioError(minioNoSuchServiceAccount, "The specified service account is not found")
	}
	delete(f.accounts, serviceAccount)
	return nil
}

// user returns a copy of a stored user, so a test reads MinIO's state, not its own.
func (f *fakeAdmin) user(name string) (fakeUser, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	user, ok := f.users[name]
	if !ok {
		return fakeUser{}, false
	}
	return fakeUser{secret: user.secret, policies: slices.Clone(user.policies)}, true
}

// policy returns a stored canned policy document.
func (f *fakeAdmin) policy(name string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	document, ok := f.policies[name]
	return string(document), ok
}

// accessKeys returns the service accounts of a user, sorted.
func (f *fakeAdmin) accessKeys(user string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.accessKeysLocked(user)
}

func (f *fakeAdmin) accessKeysLocked(user string) []string {
	var keys []string
	for key, parent := range f.accounts {
		if parent == user {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}
