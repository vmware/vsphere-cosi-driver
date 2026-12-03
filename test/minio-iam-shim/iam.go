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
	"encoding/xml"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/minio/madmin-go/v3"
)

const (
	iamNamespace = "https://iam.amazonaws.com/doc/2010-05-08/"

	// maxAccessKeys is the IAM quota of access keys per user.
	maxAccessKeys = 2

	// inlinePolicyPrefix names the MinIO canned policy that holds one IAM inline policy.
	// ':' cannot occur in an IAM name, so "<prefix>:<user>:<policy>" is unambiguous.
	inlinePolicyPrefix = "iam-inline"
)

var (
	callerKeyRE = regexp.MustCompile(`Credential=([^/,\s]+)/`)

	// IAM's name patterns without what MinIO reserves: ',' separates policy names, and
	// access keys, which user names become, may not contain ',' or '='.
	userNameRE   = regexp.MustCompile(`^[\w+.@-]{1,64}$`)
	policyNameRE = regexp.MustCompile(`^[\w+=.@-]{1,128}$`)
)

// iamError is an error the shim reports in IAM's own terms.
type iamError struct {
	status  int
	code    string
	message string
}

func (e *iamError) Error() string { return e.code + ": " + e.message }

func iamErrorf(status int, code, format string, args ...any) error {
	return &iamError{status: status, code: code, message: fmt.Sprintf(format, args...)}
}

type action func(ctx context.Context, form url.Values) (any, error)

// shim serves the IAM query API on top of MinIO users, canned policies and service
// accounts. It keeps no state: everything it reports is read back from MinIO.
type shim struct {
	admin    minioAdmin
	rootUser string
	actions  map[string]action

	// mu serializes all actions. MinIO's AddUser overwrites an existing user, so a
	// check-then-act sequence must not interleave with another.
	mu sync.Mutex
}

func newShim(admin minioAdmin, rootUser string) *shim {
	s := &shim{admin: admin, rootUser: rootUser}
	s.actions = map[string]action{
		"CreateUser":       s.createUser,
		"DeleteUser":       s.deleteUser,
		"PutUserPolicy":    s.putUserPolicy,
		"DeleteUserPolicy": s.deleteUserPolicy,
		"ListAccessKeys":   s.listAccessKeys,
		"CreateAccessKey":  s.createAccessKey,
		"DeleteAccessKey":  s.deleteAccessKey,
	}
	return s
}

func (s *shim) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeError(w, iamErrorf(http.StatusBadRequest, "MalformedQueryString", "%v", err))
		return
	}
	name := r.Form.Get("Action")

	// Only the caller's key ID is checked; the request signature is not verified.
	caller := callerKeyRE.FindStringSubmatch(r.Header.Get("Authorization"))
	if caller == nil || caller[1] != s.rootUser {
		writeError(w, iamErrorf(http.StatusForbidden, "InvalidClientTokenId",
			"The security token included in the request is invalid."))
		return
	}
	run, ok := s.actions[name]
	if !ok {
		writeError(w, iamErrorf(http.StatusBadRequest, "InvalidAction",
			"The action %s is not valid for this web service.", name))
		return
	}

	s.mu.Lock()
	result, err := run(r.Context(), r.Form)
	s.mu.Unlock()

	if err != nil {
		slog.Info("IAM action failed", "action", name, "user", r.Form.Get("UserName"), "error", err)
		writeError(w, err)
		return
	}
	slog.Info("IAM action succeeded", "action", name, "user", r.Form.Get("UserName"))
	writeXML(w, http.StatusOK, response{
		XMLName:  xml.Name{Space: iamNamespace, Local: name + "Response"},
		Result:   result,
		Metadata: responseMetadata{RequestID: requestID()},
	})
}

func (s *shim) createUser(ctx context.Context, form url.Values) (any, error) {
	user, err := param(form, "UserName", userNameRE)
	if err != nil {
		return nil, err
	}
	_, err = s.admin.GetUserInfo(ctx, user)
	if err == nil {
		return nil, iamErrorf(http.StatusConflict, "EntityAlreadyExists", "User with name %s already exists.", user)
	}
	if minioCode(err) != minioNoSuchUser {
		return nil, err
	}
	// An IAM user starts with no credential, but MinIO requires one: the user gets a
	// random secret that is never returned.
	if err := s.admin.AddUser(ctx, user, randomHex(20)); err != nil {
		return nil, err
	}
	return createUserResult{User: iamUser{Path: "/", UserName: user, CreateDate: now()}}, nil
}

func (s *shim) deleteUser(ctx context.Context, form url.Values) (any, error) {
	user, err := param(form, "UserName", userNameRE)
	if err != nil {
		return nil, err
	}
	info, err := s.lookupUser(ctx, user)
	if err != nil {
		return nil, err
	}
	keys, err := s.admin.ListServiceAccounts(ctx, user)
	if err != nil {
		return nil, err
	}
	if len(keys.Accounts) > 0 {
		return nil, iamErrorf(http.StatusConflict, "DeleteConflict", "Cannot delete entity, must delete access keys first.")
	}
	if len(attachedPolicies(info)) > 0 {
		return nil, iamErrorf(http.StatusConflict, "DeleteConflict", "Cannot delete entity, must delete policies first.")
	}
	return nil, s.admin.RemoveUser(ctx, user)
}

func (s *shim) putUserPolicy(ctx context.Context, form url.Values) (any, error) {
	user, err := param(form, "UserName", userNameRE)
	if err != nil {
		return nil, err
	}
	policyName, err := param(form, "PolicyName", policyNameRE)
	if err != nil {
		return nil, err
	}
	document, err := param(form, "PolicyDocument", nil)
	if err != nil {
		return nil, err
	}
	info, err := s.lookupUser(ctx, user)
	if err != nil {
		return nil, err
	}

	name := inlinePolicyName(user, policyName)
	if err := s.admin.AddCannedPolicy(ctx, name, []byte(document)); err != nil {
		if code := minioCode(err); code == minioMalformedPolicy || code == minioMalformedIAMPolicy {
			return nil, iamErrorf(http.StatusBadRequest, "MalformedPolicyDocument", "%v", err)
		}
		return nil, err
	}
	if slices.Contains(attachedPolicies(info), name) {
		return nil, nil
	}
	_, err = s.admin.AttachPolicy(ctx, madmin.PolicyAssociationReq{Policies: []string{name}, User: user})
	return nil, err
}

func (s *shim) deleteUserPolicy(ctx context.Context, form url.Values) (any, error) {
	user, err := param(form, "UserName", userNameRE)
	if err != nil {
		return nil, err
	}
	policyName, err := param(form, "PolicyName", policyNameRE)
	if err != nil {
		return nil, err
	}
	info, err := s.lookupUser(ctx, user)
	if err != nil {
		return nil, err
	}

	name := inlinePolicyName(user, policyName)
	if !slices.Contains(attachedPolicies(info), name) {
		return nil, iamErrorf(http.StatusNotFound, "NoSuchEntity", "The user policy with name %s cannot be found.", policyName)
	}
	if _, err := s.admin.DetachPolicy(ctx, madmin.PolicyAssociationReq{Policies: []string{name}, User: user}); err != nil {
		return nil, err
	}
	return nil, s.admin.RemoveCannedPolicy(ctx, name)
}

func (s *shim) listAccessKeys(ctx context.Context, form url.Values) (any, error) {
	user, err := param(form, "UserName", userNameRE)
	if err != nil {
		return nil, err
	}
	if _, err := s.lookupUser(ctx, user); err != nil {
		return nil, err
	}
	keys, err := s.admin.ListServiceAccounts(ctx, user)
	if err != nil {
		return nil, err
	}
	result := listAccessKeysResult{}
	for _, key := range keys.Accounts {
		status := "Active"
		if key.AccountStatus == "off" {
			status = "Inactive"
		}
		result.AccessKeys = append(result.AccessKeys, accessKey{UserName: user, AccessKeyID: key.AccessKey, Status: status})
	}
	return result, nil
}

func (s *shim) createAccessKey(ctx context.Context, form url.Values) (any, error) {
	user, err := param(form, "UserName", userNameRE)
	if err != nil {
		return nil, err
	}
	if _, err := s.lookupUser(ctx, user); err != nil {
		return nil, err
	}
	keys, err := s.admin.ListServiceAccounts(ctx, user)
	if err != nil {
		return nil, err
	}
	if len(keys.Accounts) >= maxAccessKeys {
		return nil, iamErrorf(http.StatusConflict, "LimitExceeded", "Cannot exceed quota for AccessKeysPerUser: %d", maxAccessKeys)
	}
	// With no policy of its own, a service account is limited to its parent's policies,
	// so a later PutUserPolicy or DeleteUserPolicy applies to this key, as in IAM.
	credentials, err := s.admin.AddServiceAccount(ctx, madmin.AddServiceAccountReq{TargetUser: user})
	if err != nil {
		return nil, err
	}
	return createAccessKeyResult{AccessKey: accessKey{
		UserName:        user,
		AccessKeyID:     credentials.AccessKey,
		Status:          "Active",
		SecretAccessKey: credentials.SecretKey,
		CreateDate:      now(),
	}}, nil
}

func (s *shim) deleteAccessKey(ctx context.Context, form url.Values) (any, error) {
	user, err := param(form, "UserName", userNameRE)
	if err != nil {
		return nil, err
	}
	id, err := param(form, "AccessKeyId", nil)
	if err != nil {
		return nil, err
	}
	if _, err := s.lookupUser(ctx, user); err != nil {
		return nil, err
	}
	key, err := s.admin.InfoServiceAccount(ctx, id)
	if minioCode(err) == minioNoSuchServiceAccount || (err == nil && key.ParentUser != user) {
		return nil, iamErrorf(http.StatusNotFound, "NoSuchEntity", "The Access Key with id %s cannot be found.", id)
	}
	if err != nil {
		return nil, err
	}
	return nil, s.admin.DeleteServiceAccount(ctx, id)
}

func (s *shim) lookupUser(ctx context.Context, user string) (madmin.UserInfo, error) {
	info, err := s.admin.GetUserInfo(ctx, user)
	if minioCode(err) == minioNoSuchUser {
		return info, iamErrorf(http.StatusNotFound, "NoSuchEntity", "The user with name %s cannot be found.", user)
	}
	return info, err
}

// param returns a required form value, checked against pattern when one is given.
func param(form url.Values, name string, pattern *regexp.Regexp) (string, error) {
	value := form.Get(name)
	if value == "" {
		return "", iamErrorf(http.StatusBadRequest, "ValidationError", "%s is required.", name)
	}
	if pattern != nil && !pattern.MatchString(value) {
		return "", iamErrorf(http.StatusBadRequest, "ValidationError",
			"%s %q must satisfy regular expression pattern %s.", name, value, pattern)
	}
	return value, nil
}

func inlinePolicyName(user, policy string) string {
	return inlinePolicyPrefix + ":" + user + ":" + policy
}

// attachedPolicies lists the policies attached to a user, inline or not.
func attachedPolicies(info madmin.UserInfo) []string {
	if info.PolicyName == "" {
		return nil
	}
	return strings.Split(info.PolicyName, ",")
}

func now() string { return time.Now().UTC().Format(time.RFC3339) }

func randomHex(bytes int) string {
	b := make([]byte, bytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func requestID() string { return randomHex(16) }
