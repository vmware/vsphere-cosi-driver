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

package iamfake

import (
	"encoding/xml"
	"net/url"
	"strings"
)

// Each *Result type is the body of one action's response. The XMLName tag gives the
// element name IAM uses.

type createUserResult struct {
	XMLName xml.Name `xml:"CreateUserResult"`
	User    userXML  `xml:"User"`
}

type getUserResult struct {
	XMLName xml.Name `xml:"GetUserResult"`
	User    userXML  `xml:"User"`
}

type listUsersResult struct {
	XMLName     xml.Name  `xml:"ListUsersResult"`
	Users       []userXML `xml:"Users>member"`
	IsTruncated bool      `xml:"IsTruncated"`
	Marker      string    `xml:"Marker,omitempty"`
}

type getUserPolicyResult struct {
	XMLName        xml.Name `xml:"GetUserPolicyResult"`
	UserName       string   `xml:"UserName"`
	PolicyName     string   `xml:"PolicyName"`
	PolicyDocument string   `xml:"PolicyDocument"`
}

type listUserPoliciesResult struct {
	XMLName     xml.Name `xml:"ListUserPoliciesResult"`
	PolicyNames []string `xml:"PolicyNames>member"`
	IsTruncated bool     `xml:"IsTruncated"`
	Marker      string   `xml:"Marker,omitempty"`
}

type createAccessKeyResult struct {
	XMLName   xml.Name     `xml:"CreateAccessKeyResult"`
	AccessKey accessKeyXML `xml:"AccessKey"`
}

type listAccessKeysResult struct {
	XMLName           xml.Name           `xml:"ListAccessKeysResult"`
	AccessKeyMetadata []accessKeyMetaXML `xml:"AccessKeyMetadata>member"`
	IsTruncated       bool               `xml:"IsTruncated"`
	Marker            string             `xml:"Marker,omitempty"`
}

func (s *Server) createUser(p url.Values) (*createUserResult, *apiError) {
	name, path := p.Get("UserName"), p.Get("Path")
	if path == "" {
		path = "/"
	}
	if aerr := validateUserName(name); aerr != nil {
		return nil, aerr
	}
	if aerr := validatePath(path); aerr != nil {
		return nil, aerr
	}
	if _, exists := s.users[name]; exists {
		return nil, errf("EntityAlreadyExists", "User with name %s already exists.", name)
	}
	u := &user{
		name:     name,
		path:     path,
		id:       newUserID(),
		created:  s.clock(),
		policies: map[string]string{},
		tags:     map[string]string{},
	}
	s.users[name] = u
	return &createUserResult{User: s.xmlUser(u)}, nil
}

func (s *Server) getUser(p url.Values) (*getUserResult, *apiError) {
	u, aerr := s.findUser(p.Get("UserName"))
	if aerr != nil {
		return nil, aerr
	}
	return &getUserResult{User: s.xmlUser(u)}, nil
}

func (s *Server) listUsers(p url.Values) (*listUsersResult, *apiError) {
	prefix := pathPrefixParam(p)
	var matching []*user
	for _, u := range s.sortedUsers() {
		if strings.HasPrefix(u.path, prefix) {
			matching = append(matching, u)
		}
	}
	page, truncated, marker, aerr := paginate(matching, func(u *user) string { return u.name }, p)
	if aerr != nil {
		return nil, aerr
	}
	res := &listUsersResult{IsTruncated: truncated, Marker: marker}
	for _, u := range page {
		res.Users = append(res.Users, s.xmlUser(u))
	}
	return res, nil
}

// deleteUser refuses while the user still has access keys, inline policies, group
// memberships or attached managed policies, as IAM does. A caller must remove those first.
func (s *Server) deleteUser(p url.Values) *apiError {
	u, aerr := s.findUser(p.Get("UserName"))
	if aerr != nil {
		return aerr
	}
	if len(s.userKeys(u.name)) > 0 {
		return errf("DeleteConflict", "Cannot delete entity, must delete access keys first.")
	}
	if len(u.policies) > 0 {
		return errf("DeleteConflict", "Cannot delete entity, must delete policies first.")
	}
	if len(s.groupsOf(u.name)) > 0 {
		return errf("DeleteConflict", "Cannot delete entity, must remove user from groups first.")
	}
	if len(s.attachedToUser(u.name)) > 0 {
		return errf("DeleteConflict", "Cannot delete entity, must detach all policies first.")
	}
	delete(s.users, u.name)
	return nil
}

// putUserPolicy creates or replaces an inline policy. IAM does not treat a second put
// as an error.
func (s *Server) putUserPolicy(p url.Values) *apiError {
	policyName := p.Get("PolicyName")
	if aerr := validatePolicyName(policyName); aerr != nil {
		return aerr
	}
	u, aerr := s.findUser(p.Get("UserName"))
	if aerr != nil {
		return aerr
	}
	doc := p.Get("PolicyDocument")
	if aerr := validatePolicyDocument(doc, s.policyMaxBytes); aerr != nil {
		return aerr
	}
	u.policies[policyName] = doc
	return nil
}

func (s *Server) getUserPolicy(p url.Values) (*getUserPolicyResult, *apiError) {
	policyName := p.Get("PolicyName")
	if aerr := validatePolicyName(policyName); aerr != nil {
		return nil, aerr
	}
	u, aerr := s.findUser(p.Get("UserName"))
	if aerr != nil {
		return nil, aerr
	}
	doc, ok := u.policies[policyName]
	if !ok {
		return nil, errf("NoSuchEntity", "The user policy with name %s cannot be found.", policyName)
	}
	return &getUserPolicyResult{
		UserName:       u.name,
		PolicyName:     policyName,
		PolicyDocument: encodePolicy(doc),
	}, nil
}

func (s *Server) deleteUserPolicy(p url.Values) *apiError {
	policyName := p.Get("PolicyName")
	if aerr := validatePolicyName(policyName); aerr != nil {
		return aerr
	}
	u, aerr := s.findUser(p.Get("UserName"))
	if aerr != nil {
		return aerr
	}
	if _, ok := u.policies[policyName]; !ok {
		return errf("NoSuchEntity", "The user policy with name %s cannot be found.", policyName)
	}
	delete(u.policies, policyName)
	return nil
}

func (s *Server) listUserPolicies(p url.Values) (*listUserPoliciesResult, *apiError) {
	u, aerr := s.findUser(p.Get("UserName"))
	if aerr != nil {
		return nil, aerr
	}
	page, truncated, marker, aerr := paginate(sortedPolicyNames(u), func(name string) string { return name }, p)
	if aerr != nil {
		return nil, aerr
	}
	return &listUserPoliciesResult{PolicyNames: page, IsTruncated: truncated, Marker: marker}, nil
}

// createAccessKey issues a new key. The secret is returned only here, as in IAM.
func (s *Server) createAccessKey(p url.Values) (*createAccessKeyResult, *apiError) {
	u, aerr := s.findUser(p.Get("UserName"))
	if aerr != nil {
		return nil, aerr
	}
	if len(s.userKeys(u.name)) >= s.maxKeysPerUser {
		return nil, errf("LimitExceeded", "Cannot exceed quota for AccessKeysPerUser: %d", s.maxKeysPerUser)
	}
	id := s.newKeyID()
	for s.keys[id] != nil {
		id = s.newKeyID()
	}
	k := &accessKey{
		id:      id,
		secret:  newSecret(),
		user:    u.name,
		status:  accessKeyStatusActive,
		created: s.clock(),
		seq:     s.nextSeq(),
	}
	s.keys[id] = k
	return &createAccessKeyResult{AccessKey: accessKeyXML{
		UserName:        u.name,
		AccessKeyID:     k.id,
		Status:          k.status,
		SecretAccessKey: k.secret,
		CreateDate:      k.created.UTC().Format(timeLayout),
	}}, nil
}

func (s *Server) listAccessKeys(p url.Values) (*listAccessKeysResult, *apiError) {
	u, aerr := s.findUser(p.Get("UserName"))
	if aerr != nil {
		return nil, aerr
	}
	page, truncated, marker, aerr := paginate(s.userKeys(u.name), keySortKey, p)
	if aerr != nil {
		return nil, aerr
	}
	res := &listAccessKeysResult{IsTruncated: truncated, Marker: marker}
	for _, k := range page {
		res.AccessKeyMetadata = append(res.AccessKeyMetadata, accessKeyMetaXML{
			UserName:    k.user,
			AccessKeyID: k.id,
			Status:      k.status,
			CreateDate:  k.created.UTC().Format(timeLayout),
		})
	}
	return res, nil
}

func (s *Server) updateAccessKey(p url.Values) *apiError {
	u, aerr := s.findUser(p.Get("UserName"))
	if aerr != nil {
		return aerr
	}
	status := p.Get("Status")
	if status != accessKeyStatusActive && status != accessKeyStatusInactive {
		return errf("ValidationError",
			"Value '%s' at 'status' failed to satisfy constraint: Member must satisfy enum value set: [Active, Inactive]", status)
	}
	k, aerr := s.findUserKey(u.name, p.Get("AccessKeyId"))
	if aerr != nil {
		return aerr
	}
	k.status = status
	return nil
}

func (s *Server) deleteAccessKey(p url.Values) *apiError {
	u, aerr := s.findUser(p.Get("UserName"))
	if aerr != nil {
		return aerr
	}
	k, aerr := s.findUserKey(u.name, p.Get("AccessKeyId"))
	if aerr != nil {
		return aerr
	}
	delete(s.keys, k.id)
	return nil
}
