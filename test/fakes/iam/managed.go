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
	"fmt"
	"net/url"
	"strings"
)

// defaultPolicyVersion is the one version each customer managed policy has. Policy
// versions are not modeled, so it never changes.
const defaultPolicyVersion = "v1"

// policyXML is the Policy element returned by CreatePolicy and GetPolicy.
type policyXML struct {
	PolicyName       string `xml:"PolicyName"`
	PolicyID         string `xml:"PolicyId"`
	Arn              string `xml:"Arn"`
	Path             string `xml:"Path"`
	DefaultVersionID string `xml:"DefaultVersionId"`
	AttachmentCount  int    `xml:"AttachmentCount"`
	IsAttachable     bool   `xml:"IsAttachable"`
	Description      string `xml:"Description,omitempty"`
	CreateDate       string `xml:"CreateDate"`
}

// attachedPolicyXML is the AttachedPolicy element of the attached-policy listings.
type attachedPolicyXML struct {
	PolicyName string `xml:"PolicyName"`
	PolicyArn  string `xml:"PolicyArn"`
}

type createPolicyResult struct {
	XMLName xml.Name  `xml:"CreatePolicyResult"`
	Policy  policyXML `xml:"Policy"`
}

type getPolicyResult struct {
	XMLName xml.Name  `xml:"GetPolicyResult"`
	Policy  policyXML `xml:"Policy"`
}

type listPoliciesResult struct {
	XMLName     xml.Name    `xml:"ListPoliciesResult"`
	Policies    []policyXML `xml:"Policies>member"`
	IsTruncated bool        `xml:"IsTruncated"`
	Marker      string      `xml:"Marker,omitempty"`
}

type listAttachedUserPoliciesResult struct {
	XMLName          xml.Name            `xml:"ListAttachedUserPoliciesResult"`
	AttachedPolicies []attachedPolicyXML `xml:"AttachedPolicies>member"`
	IsTruncated      bool                `xml:"IsTruncated"`
	Marker           string              `xml:"Marker,omitempty"`
}

type listAttachedGroupPoliciesResult struct {
	XMLName          xml.Name            `xml:"ListAttachedGroupPoliciesResult"`
	AttachedPolicies []attachedPolicyXML `xml:"AttachedPolicies>member"`
	IsTruncated      bool                `xml:"IsTruncated"`
	Marker           string              `xml:"Marker,omitempty"`
}

// xmlPolicy returns the Policy element for a managed policy.
func xmlPolicy(mp *managedPolicy) policyXML {
	return policyXML{
		PolicyName:       mp.name,
		PolicyID:         mp.id,
		Arn:              mp.arn,
		Path:             mp.path,
		DefaultVersionID: defaultPolicyVersion,
		AttachmentCount:  len(mp.users) + len(mp.groups),
		IsAttachable:     true,
		Description:      mp.description,
		CreateDate:       mp.created.UTC().Format(timeLayout),
	}
}

// createPolicy records a customer managed policy. Names are unique per account, whatever
// the path, so a second policy with the same name is refused.
func (s *Server) createPolicy(p url.Values) (*createPolicyResult, *apiError) {
	name, path, doc := p.Get("PolicyName"), p.Get("Path"), p.Get("PolicyDocument")
	if path == "" {
		path = "/"
	}
	if aerr := validatePolicyName(name); aerr != nil {
		return nil, aerr
	}
	if aerr := validatePath(path); aerr != nil {
		return nil, aerr
	}
	if aerr := validatePolicyDocument(doc, s.managedPolicyMaxBytes); aerr != nil {
		return nil, aerr
	}
	for _, existing := range s.managed {
		if existing.name == name {
			return nil, errf("EntityAlreadyExists",
				"A policy called %s already exists. Duplicate names are not allowed.", name)
		}
	}
	mp := &managedPolicy{
		name:        name,
		path:        path,
		arn:         fmt.Sprintf("arn:aws:iam::%s:policy%s%s", s.accountID, path, name),
		id:          newPolicyID(),
		description: p.Get("Description"),
		document:    doc,
		created:     s.clock(),
		users:       map[string]bool{},
		groups:      map[string]bool{},
		tags:        map[string]string{},
	}
	s.managed[mp.arn] = mp
	return &createPolicyResult{Policy: xmlPolicy(mp)}, nil
}

func (s *Server) getPolicy(p url.Values) (*getPolicyResult, *apiError) {
	mp, aerr := s.findPolicy(p.Get("PolicyArn"))
	if aerr != nil {
		return nil, aerr
	}
	return &getPolicyResult{Policy: xmlPolicy(mp)}, nil
}

// deletePolicy removes a managed policy. IAM refuses while the policy is attached to a
// user or a group.
func (s *Server) deletePolicy(p url.Values) *apiError {
	mp, aerr := s.findPolicy(p.Get("PolicyArn"))
	if aerr != nil {
		return aerr
	}
	if len(mp.users) > 0 || len(mp.groups) > 0 {
		return errf("DeleteConflict", "Cannot delete a policy attached to entities.")
	}
	delete(s.managed, mp.arn)
	return nil
}

// listPolicies pages through the managed policies under a path prefix, ordered by name.
func (s *Server) listPolicies(p url.Values) (*listPoliciesResult, *apiError) {
	prefix := pathPrefixParam(p)
	var matching []*managedPolicy
	for _, mp := range s.sortedManagedPolicies() {
		if strings.HasPrefix(mp.path, prefix) {
			matching = append(matching, mp)
		}
	}
	page, truncated, marker, aerr := paginate(matching, func(mp *managedPolicy) string { return mp.name }, p)
	if aerr != nil {
		return nil, aerr
	}
	res := &listPoliciesResult{IsTruncated: truncated, Marker: marker}
	for _, mp := range page {
		res.Policies = append(res.Policies, xmlPolicy(mp))
	}
	return res, nil
}

// attachUserPolicy attaches a managed policy to a user. Attaching a policy that is
// already attached is not an error, and does not count against the quota again.
func (s *Server) attachUserPolicy(p url.Values) *apiError {
	u, aerr := s.findUser(p.Get("UserName"))
	if aerr != nil {
		return aerr
	}
	mp, aerr := s.findPolicy(p.Get("PolicyArn"))
	if aerr != nil {
		return aerr
	}
	if mp.users[u.name] {
		return nil
	}
	if len(s.attachedToUser(u.name)) >= s.maxAttachedPolicies {
		return errf("LimitExceeded", "Cannot exceed quota for PoliciesPerUser: %d", s.maxAttachedPolicies)
	}
	mp.users[u.name] = true
	return nil
}

// detachUserPolicy detaches a managed policy from a user. A policy that is not attached
// to the user is NoSuchEntity.
func (s *Server) detachUserPolicy(p url.Values) *apiError {
	u, aerr := s.findUser(p.Get("UserName"))
	if aerr != nil {
		return aerr
	}
	mp, aerr := s.findPolicy(p.Get("PolicyArn"))
	if aerr != nil {
		return aerr
	}
	if !mp.users[u.name] {
		return errf("NoSuchEntity", "Policy %s is not attached to user %s.", mp.arn, u.name)
	}
	delete(mp.users, u.name)
	return nil
}

func (s *Server) listAttachedUserPolicies(p url.Values) (*listAttachedUserPoliciesResult, *apiError) {
	u, aerr := s.findUser(p.Get("UserName"))
	if aerr != nil {
		return nil, aerr
	}
	page, truncated, marker, aerr := pageAttached(s.attachedToUser(u.name), p)
	if aerr != nil {
		return nil, aerr
	}
	return &listAttachedUserPoliciesResult{AttachedPolicies: page, IsTruncated: truncated, Marker: marker}, nil
}

// attachGroupPolicy attaches a managed policy to a group, with the same rules as
// attachUserPolicy and the same per-entity quota.
func (s *Server) attachGroupPolicy(p url.Values) *apiError {
	g, aerr := s.findGroup(p.Get("GroupName"))
	if aerr != nil {
		return aerr
	}
	mp, aerr := s.findPolicy(p.Get("PolicyArn"))
	if aerr != nil {
		return aerr
	}
	if mp.groups[g.name] {
		return nil
	}
	if len(s.attachedToGroup(g.name)) >= s.maxAttachedPolicies {
		return errf("LimitExceeded", "Cannot exceed quota for PoliciesPerGroup: %d", s.maxAttachedPolicies)
	}
	mp.groups[g.name] = true
	return nil
}

// detachGroupPolicy detaches a managed policy from a group. A policy that is not attached
// to the group is NoSuchEntity.
func (s *Server) detachGroupPolicy(p url.Values) *apiError {
	g, aerr := s.findGroup(p.Get("GroupName"))
	if aerr != nil {
		return aerr
	}
	mp, aerr := s.findPolicy(p.Get("PolicyArn"))
	if aerr != nil {
		return aerr
	}
	if !mp.groups[g.name] {
		return errf("NoSuchEntity", "Policy %s is not attached to group %s.", mp.arn, g.name)
	}
	delete(mp.groups, g.name)
	return nil
}

func (s *Server) listAttachedGroupPolicies(p url.Values) (*listAttachedGroupPoliciesResult, *apiError) {
	g, aerr := s.findGroup(p.Get("GroupName"))
	if aerr != nil {
		return nil, aerr
	}
	page, truncated, marker, aerr := pageAttached(s.attachedToGroup(g.name), p)
	if aerr != nil {
		return nil, aerr
	}
	return &listAttachedGroupPoliciesResult{AttachedPolicies: page, IsTruncated: truncated, Marker: marker}, nil
}

// pageAttached returns one page of the managed policies attached to an entity. The
// PathPrefix filter applies before paging. The policies arrive ordered by name.
func pageAttached(attached []*managedPolicy, p url.Values) ([]attachedPolicyXML, bool, string, *apiError) {
	prefix := pathPrefixParam(p)
	var matching []*managedPolicy
	for _, mp := range attached {
		if strings.HasPrefix(mp.path, prefix) {
			matching = append(matching, mp)
		}
	}
	page, truncated, marker, aerr := paginate(matching, func(mp *managedPolicy) string { return mp.name }, p)
	if aerr != nil {
		return nil, false, "", aerr
	}
	out := make([]attachedPolicyXML, 0, len(page))
	for _, mp := range page {
		out = append(out, attachedPolicyXML{PolicyName: mp.name, PolicyArn: mp.arn})
	}
	return out, truncated, marker, nil
}
