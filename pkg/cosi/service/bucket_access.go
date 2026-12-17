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
	"reflect"
	"slices"
	"sort"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	cosi "sigs.k8s.io/container-object-storage-interface/proto"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/backend"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/policy"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/store"
	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
)

// ensureCredential brings the backend user to "has policy, has one key that is stored".
// Each step tolerates being repeated, so a crash at any point resumes cleanly. The key
// is created last, so a key never exists without its policy.
func (s *ProvisionerServer) ensureCredential(
	ctx context.Context,
	be backend.ObjectStoreBackend,
	user, document, fingerprint string) (*store.Credential, error) {

	stored, err := s.creds.Get(ctx, user)
	if err != nil && !store.IsNotFound(err) {
		return nil, s.fail("read stored access credential", err)
	}
	s.log.Debugw("ensuring ObjectStore access credential",
		"user", user, "storedCredential", stored != nil)

	if stored != nil {
		if stored.GrantFingerprint != fingerprint {
			return nil, status.Errorf(codes.AlreadyExists,
				"BucketAccess %q already exists with incompatible parameters", user)
		}
		keys, err := be.ListAccessKeys(ctx, user)
		switch {
		case err == nil && slices.Contains(keys, stored.AccessKeyID):
			s.log.Debugw("checked existing ObjectStore access keys",
				"user", user, "backendKeyCount", len(keys), "storedKeyPresent", true)
			for _, id := range keys {
				if id == stored.AccessKeyID {
					continue
				}
				if err := be.DeleteAccessKey(ctx, user, id); err != nil && !errors.Is(err, backend.ErrNotFound) {
					return nil, s.fail("delete stale access key", err)
				}
			}
			// Repeat grant: keep the key and repair the policy only when it changed.
			existing, err := be.GetUserPolicy(ctx, user, cositypes.AccessPolicyName)
			if err != nil && !errors.Is(err, backend.ErrNotFound) && !errors.Is(err, backend.ErrInvalidDocument) {
				return nil, s.fail("read access policy", err)
			}
			if err != nil || !samePolicy(existing, document) {
				if err := be.PutUserPolicy(ctx, user, cositypes.AccessPolicyName, document); err != nil {
					return nil, s.fail("repair access policy", err)
				}
			}
			return stored, nil
		case err != nil && !errors.Is(err, backend.ErrNotFound):
			return nil, s.fail("list access keys", err)
		}
		if err == nil {
			s.log.Debugw("stored ObjectStore access key is not present",
				"user", user, "backendKeyCount", len(keys), "storedKeyPresent", false)
		}
		s.log.Warnw("stored key is not in the ObjectStore; issuing a replacement",
			"user", user)
	}

	if err := be.CreateUser(ctx, user); err != nil && !errors.Is(err, backend.ErrAlreadyExists) {
		return nil, s.fail("create access user", err)
	}
	s.log.Debugw("ensured ObjectStore access user", "user", user)
	if err := be.PutUserPolicy(ctx, user, cositypes.AccessPolicyName, document); err != nil {
		return nil, s.fail("set access policy", err)
	}
	s.log.Debugw("ensured ObjectStore access policy", "user", user,
		"policy", cositypes.AccessPolicyName)

	// Nobody holds a key for this user, so any key found now is a stray from a crash
	// between CreateAccessKey and the store, or a leftover of lost state.
	strays, err := be.ListAccessKeys(ctx, user)
	if err != nil {
		return nil, s.fail("list access keys", err)
	}
	s.log.Debugw("checked stray ObjectStore access keys",
		"user", user, "strayKeyCount", len(strays))
	for _, id := range strays {
		if err := be.DeleteAccessKey(ctx, user, id); err != nil && !errors.Is(err, backend.ErrNotFound) {
			return nil, s.fail("delete stray access key", err)
		}
	}

	credential, err := be.CreateAccessKey(ctx, user)
	if err != nil {
		return nil, s.fail("create access key", err)
	}
	s.log.Debugw("created ObjectStore access key", "user", user)
	credential.GrantFingerprint = fingerprint
	if err := s.creds.Put(ctx, user, credential); err != nil {
		// The key was never delivered. Remove it so it does not linger unowned.
		if delErr := be.DeleteAccessKey(ctx, user, credential.AccessKeyID); delErr != nil {
			s.log.Warnw("unable to remove unstored access key", "user", user, "error", delErr)
		}
		return nil, s.fail("store access credential", err)
	}
	s.log.Debugw("stored ObjectStore access credential", "user", user)
	s.log.Infow("issued an access key", "user", user)
	return &credential, nil
}

// probe waits until the object store accepts the key, so COSI marks the BucketAccess ready only
// when the workload can actually use it. It lists one bucket. A user that may not list
// is tested on AccessDenied instead, which still proves the key is recognized.
func (s *ProvisionerServer) probe(
	ctx context.Context,
	be backend.ObjectStoreBackend,
	user string,
	credential store.Credential,
	accesses []policy.BucketAccess) error {

	bucket, mustList := accesses[0].Bucket, accesses[0].NeedsBucketListing()
	for _, access := range accesses {
		if access.NeedsBucketListing() {
			bucket, mustList = access.Bucket, true
			break
		}
	}

	probeCtx, cancel := context.WithTimeout(ctx, s.probeTimeout)
	defer cancel()

	attempt := 0
	s.log.Debugw("starting ObjectStore credential probe",
		"user", user, "bucket", bucket, "mustList", mustList,
		"accessKeySuffix", accessKeyIDSuffix(credential.AccessKeyID),
		"probeTimeout", s.probeTimeout.String(), "s3Endpoint", be.S3Endpoint(),
		"region", be.Region())

	for {
		attempt++
		err := be.Probe(probeCtx, credential, bucket)
		if err == nil || (!mustList && errors.Is(err, backend.ErrAccessDenied)) {
			s.log.Debugw("ObjectStore credential probe succeeded",
				"user", user, "bucket", bucket, "attempt", attempt,
				"accessKeySuffix", accessKeyIDSuffix(credential.AccessKeyID),
				"accessDeniedAccepted", err != nil)
			return nil
		}
		s.log.Debugw("ObjectStore credential probe failed",
			"user", user, "bucket", bucket, "attempt", attempt,
			"accessKeySuffix", accessKeyIDSuffix(credential.AccessKeyID), "error", err)
		if ctx.Err() != nil {
			return fail(ctx.Err())
		}

		select {
		case <-probeCtx.Done():
			// The key stays stored, so the retry reuses it and mints no second key.
			s.log.Debugw("ObjectStore credential probe timed out",
				"user", user, "bucket", bucket, "attempts", attempt,
				"accessKeySuffix", accessKeyIDSuffix(credential.AccessKeyID),
				"probeTimeout", s.probeTimeout.String(), "lastError", err)
			return status.Errorf(codes.Unavailable,
				"the object store has not accepted the new key for bucket %q within %s: %v", bucket, s.probeTimeout, err)
		case <-time.After(s.probeInterval):
		}
	}
}

func accessKeyIDSuffix(accessKeyID string) string {
	const suffixLength = 4
	if len(accessKeyID) <= suffixLength {
		return accessKeyID
	}
	return accessKeyID[len(accessKeyID)-suffixLength:]
}

// DriverGenerateBucketAccessId is phase 1 of access provisioning. The account
// name is already a COSI UID-backed, globally unique idempotency key, so use it
// as the backend account ID without creating any object-store resource.
func (s *ProvisionerServer) DriverGenerateBucketAccessId(
	ctx context.Context,
	req *cosi.DriverGenerateBucketAccessIdRequest) (
	*cosi.DriverGenerateBucketAccessIdResponse, error) {

	account := req.GetAccountName()
	if err := validateUserName(account); err != nil {
		return nil, err
	}
	if protocol := req.GetProtocol(); protocol != nil && protocol.GetType() != cosi.ObjectProtocol_S3 {
		return nil, invalid("protocol %q is not supported, only S3 is", protocol.GetType())
	}
	if authentication := req.GetAuthenticationType(); authentication != nil && authentication.GetType() != cosi.AuthenticationType_KEY {
		return nil, invalid("authentication type %q is not supported, use Key", authentication.GetType())
	}
	if err := validateAccessClassParameters(req.GetParameters()); err != nil {
		return nil, err
	}
	if _, err := s.backends.ForObjectStore(ctx, req.GetParameters()); err != nil {
		return nil, s.fail("select backend for access ID generation", err)
	}
	s.log.Debugw("generated COSI BucketAccess account ID",
		"accountID", account, "objectStore", req.GetParameters()[cositypes.ParameterObjectStore],
		"project", req.GetParameters()[cositypes.ParameterProject])
	return &cosi.DriverGenerateBucketAccessIdResponse{AccountId: account}, nil
}

// DriverGrantBucketAccess creates one backend user per BucketAccess. COSI repeats the
// call for an existing access, and the object store shows a secret key only once, so a repeat
// returns the key kept in the credential store instead of minting a new one.
func (s *ProvisionerServer) DriverGrantBucketAccess(
	ctx context.Context,
	req *cosi.DriverGrantBucketAccessRequest) (
	*cosi.DriverGrantBucketAccessResponse, error) {

	user := req.GetAccountId()
	if err := validateUserName(user); err != nil {
		return nil, err
	}
	if err := validateS3Protocol(req.GetProtocol()); err != nil {
		return nil, err
	}
	switch req.GetAuthenticationType().GetType() {
	case cosi.AuthenticationType_KEY:
	case cosi.AuthenticationType_SERVICE_ACCOUNT:
		return nil, invalid("ServiceAccount authentication is not supported, use Key")
	default:
		return nil, invalid("authentication type %q is not supported, use Key", req.GetAuthenticationType().GetType())
	}
	if err := validateAccessClassParameters(req.GetParameters()); err != nil {
		return nil, err
	}
	accesses, err := bucketAccesses(req.GetBuckets())
	if err != nil {
		return nil, err
	}
	bucketIDs := make([]string, 0, len(accesses))
	for _, access := range accesses {
		bucketIDs = append(bucketIDs, access.Bucket)
	}
	s.log.Debugw("granting COSI BucketAccess",
		"accountID", user, "objectStore", req.GetParameters()[cositypes.ParameterObjectStore],
		"project", req.GetParameters()[cositypes.ParameterProject],
		"buckets", bucketIDs)
	for _, access := range accesses {
		if err := s.authorizeBucket(ctx, access.Bucket, req.GetParameters()); err != nil {
			return nil, err
		}
	}
	document, err := policy.Build(accesses)
	if err != nil {
		return nil, invalid("%v", err)
	}
	fingerprint := grantFingerprint(req, accesses)

	unlock, err := s.locks.lockContext(ctx, "user/"+user)
	if err != nil {
		return nil, s.fail("acquire access user lock", err)
	}
	defer unlock()

	be, err := s.backends.ForObjectStore(ctx, req.GetParameters())
	if err != nil {
		return nil, s.fail("select backend for access grant", err)
	}
	iamEndpoint := "<unavailable>"
	if reporter, ok := be.(interface{ IAMEndpoint() string }); ok {
		iamEndpoint = reporter.IAMEndpoint()
	}
	s.log.Debugw("selected ObjectStore backend for BucketAccess",
		"accountID", user, "objectStore", req.GetParameters()[cositypes.ParameterObjectStore],
		"project", req.GetParameters()[cositypes.ParameterProject],
		"iamEndpoint", iamEndpoint, "s3Endpoint", be.S3Endpoint(), "region", be.Region())

	// Fail before creating anything when a bucket is missing.
	for _, access := range accesses {
		exists, err := be.BucketExists(ctx, access.Bucket)
		if err != nil {
			return nil, s.fail("check access bucket existence", err)
		}
		if !exists {
			return nil, status.Errorf(codes.NotFound, "bucket %q does not exist", access.Bucket)
		}
	}

	credential, err := s.ensureCredential(ctx, be, user, document, fingerprint)
	if err != nil {
		return nil, err
	}
	if err := s.probe(ctx, be, user, *credential, accesses); err != nil {
		return nil, err
	}

	response := &cosi.DriverGrantBucketAccessResponse{
		Credentials: &cosi.CredentialInfo{S3: &cosi.S3CredentialInfo{
			AccessKeyId:     credential.AccessKeyID,
			AccessSecretKey: credential.SecretKey,
		}},
	}
	for _, access := range accesses {
		response.Buckets = append(response.Buckets, &cosi.DriverGrantBucketAccessResponse_AccessGrantedBucket{
			BucketId:   access.Bucket,
			BucketInfo: bucketInfo(be, access.Bucket),
		})
	}
	return response, nil
}

// DriverRevokeBucketAccess removes the user, its keys and its policy, then the stored
// credential. Every step treats "not found" as done, so it is safe to repeat.
func (s *ProvisionerServer) DriverRevokeBucketAccess(
	ctx context.Context,
	req *cosi.DriverRevokeBucketAccessRequest) (
	*cosi.DriverRevokeBucketAccessResponse, error) {

	user := req.GetAccountId()
	if err := validateUserName(user); err != nil {
		return nil, err
	}
	if err := validateS3Protocol(req.GetProtocol()); err != nil {
		return nil, err
	}
	if req.GetAuthenticationType().GetType() != cosi.AuthenticationType_KEY {
		return nil, invalid("authentication type %q is not supported, use Key", req.GetAuthenticationType().GetType())
	}
	if err := validateExistingBucketParameters(req.GetParameters()); err != nil {
		return nil, err
	}
	// Validate the recorded bucket IDs, but do not re-authorize them. A policy may
	// be removed before its BucketAccess is deleted; cleanup must still complete.
	if _, err := revokedBucketIDs(req.GetBuckets()); err != nil {
		return nil, err
	}

	unlock, err := s.locks.lockContext(ctx, "user/"+user)
	if err != nil {
		return nil, s.fail("acquire access user lock", err)
	}
	defer unlock()

	be, err := s.backends.ForObjectStore(ctx, req.GetParameters())
	if err != nil {
		return nil, s.fail("select backend for access revocation", err)
	}

	keys, err := be.ListAccessKeys(ctx, user)
	if err != nil && !errors.Is(err, backend.ErrNotFound) {
		return nil, s.fail("list access keys for revocation", err)
	}
	for _, id := range keys {
		if err := be.DeleteAccessKey(ctx, user, id); err != nil && !errors.Is(err, backend.ErrNotFound) {
			return nil, s.fail("delete access key", err)
		}
	}
	// The user goes last. Many IAM implementations refuse DeleteUser while keys or
	// policies remain, and this order is safe either way.
	if err := be.DeleteUserPolicy(ctx, user, cositypes.AccessPolicyName); err != nil && !errors.Is(err, backend.ErrNotFound) {
		return nil, s.fail("delete access policy", err)
	}
	if err := be.DeleteUser(ctx, user); err != nil && !errors.Is(err, backend.ErrNotFound) {
		return nil, s.fail("delete access user", err)
	}
	if err := s.creds.Delete(ctx, user); err != nil {
		return nil, s.fail("delete stored access credential", err)
	}
	s.log.Infow("revoked bucket access", "user", user)
	return &cosi.DriverRevokeBucketAccessResponse{}, nil
}

// samePolicy compares two policy documents by meaning: whitespace, key order,
// action order and string-versus-list Resource differences are ignored, so a
// normalized document from the object store does not cause needless rewrites.
func samePolicy(a, b string) bool {
	x, okA := normalizePolicy(a)
	y, okB := normalizePolicy(b)
	if !okA || !okB {
		return false
	}
	return reflect.DeepEqual(x, y)
}

type policyStatement struct {
	Sid      string   `json:"Sid"`
	Effect   string   `json:"Effect"`
	Action   []string `json:"Action"`
	Resource []string `json:"Resource"`
}

func normalizePolicy(raw string) ([]policyStatement, bool) {
	var doc struct {
		Statement []json.RawMessage `json:"Statement"`
	}
	if json.Unmarshal([]byte(raw), &doc) != nil {
		return nil, false
	}
	if doc.Statement == nil {
		return nil, false
	}
	normalized := make([]policyStatement, 0, len(doc.Statement))
	for _, rawStatement := range doc.Statement {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(rawStatement, &fields); err != nil {
			return nil, false
		}
		for field := range fields {
			switch field {
			case "Sid", "Effect", "Action", "Resource":
			default:
				return nil, false
			}
		}
		if len(fields) != 4 {
			return nil, false
		}

		var statement struct {
			Sid      string `json:"Sid"`
			Effect   string `json:"Effect"`
			Action   any    `json:"Action"`
			Resource any    `json:"Resource"`
		}
		if err := json.Unmarshal(rawStatement, &statement); err != nil {
			return nil, false
		}
		action, ok := sortedStrings(statement.Action)
		if !ok {
			return nil, false
		}
		resource, ok := sortedStrings(statement.Resource)
		if !ok {
			return nil, false
		}
		normalized = append(normalized, policyStatement{
			Sid: statement.Sid, Effect: statement.Effect, Action: action, Resource: resource,
		})
	}
	sort.Slice(normalized, func(i, j int) bool { return normalized[i].Sid < normalized[j].Sid })
	return normalized, true
}

func sortedStrings(v any) ([]string, bool) {
	var out []string
	switch t := v.(type) {
	case string:
		out = []string{t}
	case []any:
		for _, e := range t {
			str, ok := e.(string)
			if !ok {
				return nil, false
			}
			out = append(out, str)
		}
	default:
		return nil, false
	}
	sort.Strings(out)
	return out, true
}
