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

// Package iamfake is an in-memory fake of the AWS IAM Query API for tests.
//
// It answers the IAM actions the vSphere COSI driver uses, and the rest of the user,
// group, managed-policy, tag and access-key surface, over HTTP. The AWS SDK clients the
// driver builds talk to it unchanged, so tests exercise real request signing, XML
// decoding and SDK error types instead of hand-written stubs.
//
// Modeled: users, groups and paths; inline policies on users and on groups, stored as
// submitted and returned URL-encoded as IAM does; customer managed policies, each with
// one version (v1), attached to users and groups; tags on users and on managed
// policies; access keys with Active and Inactive status; pagination with MaxItems and
// Marker; the IAM quotas for policy size, attached policies per user or group, groups
// per user, tags per user or policy, and access keys per user; the rules that a user,
// group or managed policy cannot be deleted while something still depends on it; error
// codes with their HTTP status; injected faults; AWS Signature Version 4 authentication
// against one admin credential; and the clock-skew window.
//
// Not modeled: per-principal authorization (an authenticated admin may call any
// action); policy versions, so there is no version API and every policy reports v1;
// permissions boundaries; roles; instance profiles; MFA devices; signing certificates;
// identity providers; group tags; and account settings. Tags sent with CreateUser or CreatePolicy are ignored, and so are the
// Scope and OnlyAttached filters of ListPolicies. Use TagUser and TagPolicy to tag.
package iamfake

import (
	"bufio"
	"bytes"
	"encoding/xml"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/iam"
)

const (
	apiNamespace                 = "https://iam.amazonaws.com/doc/2010-05-08/"
	defaultAccountID             = "000000000000"
	defaultPolicyMaxBytes        = 2048 // IAM quota for an inline policy on a user
	defaultGroupPolicyMaxBytes   = 5120 // IAM quota for an inline policy on a group
	defaultManagedPolicyMaxBytes = 6144 // IAM quota for a customer managed policy
	defaultMaxKeysPerUser        = 2    // IAM quota for access keys per user
	defaultMaxAttachedPolicies   = 10   // IAM quota for managed policies attached to a user or a group
	defaultMaxGroupsPerUser      = 10   // IAM quota for groups per user
	defaultMaxTags               = 50   // IAM quota for tags on a user or a managed policy
	maxRequestBytes              = 1 << 20
)

// Forever makes a Fault apply to every matching request.
const Forever = -1

// Fault makes matching requests fail with Code before the action runs.
type Fault struct {
	// Action is the IAM action to fail, for example "GetUser". Empty matches every action.
	Action string
	// Code is the IAM error code to return, for example "ServiceFailure". Its HTTP
	// status comes from the IAM table.
	Code string
	// Times is how many matching requests fail. Zero means once, and Forever means
	// every matching request.
	Times int
}

// Call records one request the server handled, including the ones it rejected.
type Call struct {
	Action    string
	UserName  string
	Status    int
	ErrorCode string
}

// Option configures a Server.
type Option func(*Server)

// WithAccountID sets the account ID used in ARNs. The default is 000000000000.
func WithAccountID(id string) Option {
	return func(s *Server) { s.accountID = id }
}

// WithAdminCredentials turns on SigV4 authentication. Only requests signed with this
// key pair are accepted. Without this option the server accepts unsigned requests.
func WithAdminCredentials(accessKeyID, secretKey string) Option {
	return func(s *Server) { s.adminKeyID, s.adminSecret = accessKeyID, secretKey }
}

// WithClock replaces the clock used for create dates and the signature skew check.
func WithClock(now func() time.Time) Option {
	return func(s *Server) { s.clock = now }
}

// WithPolicySizeLimit sets the largest accepted inline policy, in bytes.
func WithPolicySizeLimit(bytes int) Option {
	return func(s *Server) { s.policyMaxBytes = bytes }
}

// WithAccessKeysPerUser sets the access-key quota per user.
func WithAccessKeysPerUser(n int) Option {
	return func(s *Server) { s.maxKeysPerUser = n }
}

// WithGroupPolicySizeLimit sets the largest accepted inline group policy, in bytes.
func WithGroupPolicySizeLimit(bytes int) Option {
	return func(s *Server) { s.groupPolicyMaxBytes = bytes }
}

// WithManagedPolicySizeLimit sets the largest accepted customer managed policy, in bytes.
func WithManagedPolicySizeLimit(bytes int) Option {
	return func(s *Server) { s.managedPolicyMaxBytes = bytes }
}

// WithAttachedPoliciesPerEntity sets how many managed policies one user can have
// attached, and separately how many one group can have attached.
func WithAttachedPoliciesPerEntity(n int) Option {
	return func(s *Server) { s.maxAttachedPolicies = n }
}

// WithGroupsPerUser sets how many groups one user can belong to.
func WithGroupsPerUser(n int) Option {
	return func(s *Server) { s.maxGroupsPerUser = n }
}

// WithTagsPerEntity sets how many tags one user can have, and separately how many one
// managed policy can have.
func WithTagsPerEntity(n int) Option {
	return func(s *Server) { s.maxTags = n }
}

// Server is a running fake IAM endpoint. Its state lives in memory and is lost when
// the test ends.
type Server struct {
	accountID             string
	adminKeyID            string
	adminSecret           string
	clock                 func() time.Time
	policyMaxBytes        int
	groupPolicyMaxBytes   int
	managedPolicyMaxBytes int
	maxKeysPerUser        int
	maxAttachedPolicies   int
	maxGroupsPerUser      int
	maxTags               int

	// newKeyID makes access key IDs. Tests replace it to force collisions.
	newKeyID func() string

	mu      sync.Mutex
	users   map[string]*user
	keys    map[string]*accessKey
	groups  map[string]*group
	managed map[string]*managedPolicy // keyed by ARN
	faults  []*Fault
	calls   []Call
	seq     uint64
}

// New creates an in-memory fake IAM server for the duration of t.
func New(t testing.TB, opts ...Option) *Server {
	t.Helper()
	s := &Server{
		accountID:             defaultAccountID,
		clock:                 time.Now,
		policyMaxBytes:        defaultPolicyMaxBytes,
		groupPolicyMaxBytes:   defaultGroupPolicyMaxBytes,
		managedPolicyMaxBytes: defaultManagedPolicyMaxBytes,
		maxKeysPerUser:        defaultMaxKeysPerUser,
		maxAttachedPolicies:   defaultMaxAttachedPolicies,
		maxGroupsPerUser:      defaultMaxGroupsPerUser,
		maxTags:               defaultMaxTags,
		newKeyID:              newAccessKeyID,
		users:                 map[string]*user{},
		keys:                  map[string]*accessKey{},
		groups:                map[string]*group{},
		managed:               map[string]*managedPolicy{},
	}
	for _, opt := range opts {
		opt(s)
	}
	if (s.adminKeyID == "") != (s.adminSecret == "") {
		t.Fatal("iamfake: WithAdminCredentials needs both an access key ID and a secret")
	}
	return s
}

// URL returns the endpoint to set as the IAM endpoint of a client.
func (s *Server) URL() string { return "http://iam.test" }

// HTTPClient returns an HTTP client for talking to the server directly.
func (s *Server) HTTPClient() *http.Client {
	return &http.Client{Transport: inMemoryTransport{handler: s}}
}

type inMemoryTransport struct {
	handler http.Handler
}

func (t inMemoryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var wire bytes.Buffer
	if err := req.Write(&wire); err != nil {
		return nil, err
	}
	serverReq, err := http.ReadRequest(bufio.NewReader(&wire))
	if err != nil {
		return nil, err
	}
	serverReq = serverReq.WithContext(req.Context())
	serverReq.RemoteAddr = "in-memory"
	defer serverReq.Body.Close()

	recorder := httptest.NewRecorder()
	t.handler.ServeHTTP(recorder, serverReq)
	return recorder.Result(), nil
}

// SDKClient returns an AWS SDK IAM client configured the way the driver configures
// its own: the given static credentials and this server as the endpoint.
func (s *Server) SDKClient(accessKeyID, secretKey string) *iam.Client {
	return iam.NewFromConfig(aws.Config{
		Region:      "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider(accessKeyID, secretKey, ""),
		HTTPClient:  s.HTTPClient(),
	}, func(o *iam.Options) {
		o.BaseEndpoint = aws.String(s.URL())
	})
}

// InjectFault makes matching requests fail with f.Code until f is used up.
func (s *Server) InjectFault(f Fault) {
	if f.Times == 0 {
		f.Times = 1
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults = append(s.faults, &f)
}

// Calls returns every request handled so far, in arrival order.
func (s *Server) Calls() []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Call(nil), s.calls...)
}

// Users returns the names of all users, sorted.
func (s *Server) Users() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	names := make([]string, 0, len(s.users))
	for _, u := range s.sortedUsers() {
		names = append(names, u.name)
	}
	return names
}

// HasUser reports whether a user with this name exists.
func (s *Server) HasUser(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.users[name]
	return ok
}

// PolicyNames returns the inline policy names of a user, sorted. It returns nil when
// the user does not exist.
func (s *Server) PolicyNames(name string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.users[name]
	if !ok {
		return nil
	}
	return sortedPolicyNames(u)
}

// Policy returns an inline policy document exactly as it was stored.
func (s *Server) Policy(userName, policyName string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.users[userName]
	if !ok {
		return "", false
	}
	doc, ok := u.policies[policyName]
	return doc, ok
}

// AccessKeyIDs returns a user's access key IDs in creation order.
func (s *Server) AccessKeyIDs(userName string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for _, k := range s.userKeys(userName) {
		ids = append(ids, k.id)
	}
	return ids
}

// AccessKeyStatus returns "Active" or "Inactive" for an access key, and false when
// the key does not exist.
func (s *Server) AccessKeyStatus(id string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k, ok := s.keys[id]
	if !ok {
		return "", false
	}
	return k.status, true
}

// ManagedPolicies returns the ARNs of all customer managed policies, sorted.
func (s *Server) ManagedPolicies() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return sortedKeys(s.managed)
}

// Groups returns the names of all groups, sorted.
func (s *Server) Groups() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return sortedKeys(s.groups)
}

// GroupMembers returns the names of a group's members, sorted. It returns nil when the
// group does not exist.
func (s *Server) GroupMembers(name string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	g, ok := s.groups[name]
	if !ok {
		return nil
	}
	return sortedKeys(g.members)
}

// UserTags returns a copy of a user's tags, keyed by tag key. It returns nil when the
// user does not exist.
func (s *Server) UserTags(name string) map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.users[name]
	if !ok {
		return nil
	}
	return maps.Clone(u.tags)
}

// PolicyTags returns a copy of a managed policy's tags, keyed by tag key. It returns nil
// when no managed policy has this ARN.
func (s *Server) PolicyTags(arn string) map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	mp, ok := s.managed[arn]
	if !ok {
		return nil
	}
	return maps.Clone(mp.tags)
}

// ServeHTTP answers one IAM Query API request. Every request is checked in the same
// order IAM uses: the signature, injected faults, then the action itself.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	requestID := newRequestID()
	body, params, aerr := readForm(r)
	action, userName := params.Get("Action"), params.Get("UserName")

	var result any
	s.mu.Lock()
	if aerr == nil {
		aerr = s.authenticate(r, body)
	}
	if aerr == nil {
		aerr = s.injectedFault(action)
	}
	if aerr == nil {
		result, aerr = s.dispatch(action, params)
	}
	call := Call{Action: action, UserName: userName, Status: http.StatusOK}
	if aerr != nil {
		call.Status, call.ErrorCode = aerr.Status, aerr.Code
	}
	s.calls = append(s.calls, call)
	s.mu.Unlock()

	if aerr != nil {
		writeError(w, requestID, aerr)
		return
	}
	writeXML(w, http.StatusOK, responseEnvelope{
		XMLName:  xml.Name{Local: action + "Response"},
		Xmlns:    apiNamespace,
		Result:   result,
		Metadata: responseMetadata{RequestID: requestID},
	})
}

// injectedFault consumes one matching fault and returns its error, or nil.
// The caller must hold s.mu.
func (s *Server) injectedFault(action string) *apiError {
	for _, f := range s.faults {
		if f.Times == 0 || (f.Action != "" && f.Action != action) {
			continue
		}
		if f.Times > 0 {
			f.Times--
		}
		return errf(f.Code, "injected fault for %s", action)
	}
	return nil
}

// readForm reads the request body once. The body is kept for signature checks.
func readForm(r *http.Request) ([]byte, url.Values, *apiError) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBytes))
	if err != nil {
		return nil, url.Values{}, errf("InvalidInput", "reading request body: %v", err)
	}
	params, err := url.ParseQuery(string(body))
	if err != nil {
		return body, url.Values{}, errf("InvalidInput", "malformed request body")
	}
	return body, params, nil
}

// dispatch runs one action. The caller must hold s.mu.
func (s *Server) dispatch(action string, p url.Values) (any, *apiError) {
	switch action {
	case "CreateUser":
		return s.createUser(p)
	case "GetUser":
		return s.getUser(p)
	case "ListUsers":
		return s.listUsers(p)
	case "DeleteUser":
		return nil, s.deleteUser(p)
	case "PutUserPolicy":
		return nil, s.putUserPolicy(p)
	case "GetUserPolicy":
		return s.getUserPolicy(p)
	case "DeleteUserPolicy":
		return nil, s.deleteUserPolicy(p)
	case "ListUserPolicies":
		return s.listUserPolicies(p)
	case "CreateAccessKey":
		return s.createAccessKey(p)
	case "ListAccessKeys":
		return s.listAccessKeys(p)
	case "UpdateAccessKey":
		return nil, s.updateAccessKey(p)
	case "DeleteAccessKey":
		return nil, s.deleteAccessKey(p)
	case "CreatePolicy":
		return s.createPolicy(p)
	case "GetPolicy":
		return s.getPolicy(p)
	case "DeletePolicy":
		return nil, s.deletePolicy(p)
	case "ListPolicies":
		return s.listPolicies(p)
	case "AttachUserPolicy":
		return nil, s.attachUserPolicy(p)
	case "DetachUserPolicy":
		return nil, s.detachUserPolicy(p)
	case "ListAttachedUserPolicies":
		return s.listAttachedUserPolicies(p)
	case "AttachGroupPolicy":
		return nil, s.attachGroupPolicy(p)
	case "DetachGroupPolicy":
		return nil, s.detachGroupPolicy(p)
	case "ListAttachedGroupPolicies":
		return s.listAttachedGroupPolicies(p)
	case "CreateGroup":
		return s.createGroup(p)
	case "GetGroup":
		return s.getGroup(p)
	case "ListGroups":
		return s.listGroups(p)
	case "DeleteGroup":
		return nil, s.deleteGroup(p)
	case "AddUserToGroup":
		return nil, s.addUserToGroup(p)
	case "RemoveUserFromGroup":
		return nil, s.removeUserFromGroup(p)
	case "ListGroupsForUser":
		return s.listGroupsForUser(p)
	case "PutGroupPolicy":
		return nil, s.putGroupPolicy(p)
	case "GetGroupPolicy":
		return s.getGroupPolicy(p)
	case "DeleteGroupPolicy":
		return nil, s.deleteGroupPolicy(p)
	case "ListGroupPolicies":
		return s.listGroupPolicies(p)
	case "TagUser":
		return nil, s.tagUser(p)
	case "UntagUser":
		return nil, s.untagUser(p)
	case "ListUserTags":
		return s.listUserTags(p)
	case "TagPolicy":
		return nil, s.tagPolicy(p)
	case "UntagPolicy":
		return nil, s.untagPolicy(p)
	case "ListPolicyTags":
		return s.listPolicyTags(p)
	default:
		return nil, errf("InvalidAction", "Could not find operation %s for version NONE.", action)
	}
}
